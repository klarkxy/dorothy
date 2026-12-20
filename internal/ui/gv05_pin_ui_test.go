package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func startGV05UIEngine(t *testing.T, dataDir string, nowFn func() time.Time) *core.Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	eng, err := core.NewEngine(core.EngineOptions{
		Config:         cfg,
		Now:            nowFn,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("core.NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("core.Engine.Start: %v", err)
	}
	return eng
}

func seedGV05UIView(t *testing.T, eng *core.Engine, ws, segID, msgID, blockID, title string) storage.CreateGeneratedViewResult {
	t.Helper()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	rawSrc := strings.Join([]string{
		`title = "` + title + `"`,
		`t = Table([Col("id", "任务"), Col("reason", "原因")], [["task-101", "test_failure"], ["task-102", "timeout"]], sortable=true)`,
		`root = Stack([Text("` + title + `"), t])`,
	}, "\n")
	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: ws,
		SegmentID:   segID,
		MessageID:   msgID,
		BlockID:     blockID,
	}
	layout := model.NormalizedViewLayout{
		SchemaVersion:   model.GeneratedViewSchemaVersion,
		Title:           title,
		RedactedSummary: "摘要：" + title,
		Root: &model.ProjectedNode{
			NodeID:   "root",
			StableID: true,
			Type:     model.ProjectedNodeStack,
		},
	}
	res, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcKey,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: owner.Kind,
			CallerID:   owner.ID,
		},
		RawSource: rawSrc,
		Layout:    layout,
		CreatedBy: "ui",
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(%s/%s): %v", ws, title, err)
	}
	return res
}

func TestGV05_UIPinRestoreReopenAcrossCloseWorkspaceSwitchAndRestart(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	eng1 := startGV05UIEngine(t, dataDir, nowFn)
	snap1 := eng1.Snapshot()
	mainSegID := snap1.Segment.SegmentID
	if mainSegID == "" {
		mainSegID = "seg-main"
	}

	viewA := seedGV05UIView(t, eng1, "ws-alpha", mainSegID, mainSegID+"#001", "dv-0", "最近七天失败任务")
	viewB := seedGV05UIView(t, eng1, "ws-beta", mainSegID, mainSegID+"#002", "dv-0", "Beta 项目任务")

	st1 := NewState(eng1)
	fakeWV1 := NewFakeWebViewBackend()
	st1.Sidebar().SetBackend(fakeWV1)
	pinHost1 := st1.DeepViewPin()

	// 1. Pin in ws-alpha + repeat pin -> unique dormant entry, zero WebViews mounted!
	pinned1, err := pinHost1.PinDefinition(context.Background(), model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: viewA.Definition.DefinitionID,
		Label:        "失败任务看板",
		Preferences: model.PinnedViewPreferences{
			FilterColumn: "reason",
			FilterValue:  "test_failure",
			SortColumn:   "id",
			SortAsc:      true,
		},
	})
	if err != nil {
		t.Fatalf("PinDefinition #1: %v", err)
	}
	pinnedDup, err := pinHost1.PinDefinition(context.Background(), model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: viewA.Definition.DefinitionID,
		Label:        "失败任务看板",
		Preferences: model.PinnedViewPreferences{
			FilterColumn: "reason",
			FilterValue:  "test_failure",
			SortColumn:   "id",
			SortAsc:      true,
		},
	})
	if err != nil {
		t.Fatalf("PinDefinition #2: %v", err)
	}
	if pinnedDup.PinID != pinned1.PinID {
		t.Fatalf("repeat pin produced duplicate PinID: %q vs %q", pinnedDup.PinID, pinned1.PinID)
	}
	if sbMetrics := st1.Sidebar().Snapshot().Metrics; sbMetrics.MountedCount != 0 || sbMetrics.WakeCount != 0 || sbMetrics.RefreshCount != 0 {
		t.Fatalf("pinning must NOT mount WebView or wake/refresh: %+v", sbMetrics)
	}
	if len(st1.Sidebar().PinnedAppsForWorkspace("ws-alpha")) != 1 {
		t.Fatalf("expected 1 unique pin in ws-alpha, got %d", len(st1.Sidebar().PinnedAppsForWorkspace("ws-alpha")))
	}

	// Pin viewB in ws-beta.
	if _, err := pinHost1.PinDefinition(context.Background(), model.ViewPinRequest{
		WorkspaceID:  "ws-beta",
		DefinitionID: viewB.Definition.DefinitionID,
		Label:        "Beta 看板",
	}); err != nil {
		t.Fatalf("PinDefinition ws-beta: %v", err)
	}

	// 2. Reopen pinned view in ws-alpha, verify fresh ViewID, dormant/read-only badge, and zero executions.
	open1, reopened1, err := pinHost1.ReopenPinnedView(context.Background(), "ws-alpha", pinned1.PinID, "", false)
	if err != nil {
		t.Fatalf("ReopenPinnedView #1: %v", err)
	}
	if open1 == nil || open1.ViewID == "" || !open1.ReadOnly {
		t.Fatalf("expected read-only opened side snapshot, got %+v", open1)
	}
	if !strings.Contains(open1.Subtitle, model.PinnedViewDormancyLabel) || !strings.Contains(open1.Subtitle, "仅快照") || !strings.Contains(open1.Subtitle, "快照时间") {
		t.Fatalf("expected dormant + capability + freshness subtitle, got %q", open1.Subtitle)
	}
	if reopened1.QueryExecuted || reopened1.ToolExecuted || reopened1.ReflexExecuted || reopened1.ModelTurns != 0 || reopened1.RulesCreated != 0 {
		t.Fatalf("reopen violated zero-execution invariant: %+v", reopened1)
	}

	// 3. Close view, switch workspace ws-alpha -> ws-beta -> ws-alpha.
	if !st1.Sidebar().CloseApp(open1.AppID) {
		t.Fatalf("CloseApp(%s) returned false", open1.AppID)
	}
	if _, err := pinHost1.SwitchWorkspace(context.Background(), "ws-alpha", "ws-beta", ""); err != nil {
		t.Fatalf("SwitchWorkspace -> ws-beta: %v", err)
	}
	betaPins := st1.Sidebar().PinnedAppsForWorkspace("ws-beta")
	if len(betaPins) != 1 || betaPins[0].WorkspaceID != "ws-beta" || betaPins[0].DefinitionID != viewB.Definition.DefinitionID {
		t.Fatalf("ws-beta pin isolation mismatch: %+v", betaPins)
	}
	if st1.Sidebar().Snapshot().Metrics.MountedCount != 0 {
		t.Fatalf("workspace switch restore must stay strictly dormant (MountedCount=0)")
	}

	// 4. Full Core + UI restart (100% offline/model-free).
	st1.Sidebar().CloseAll()
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	eng2 := startGV05UIEngine(t, dataDir, func() time.Time { return now.Add(12 * time.Hour) })
	defer func() { _ = eng2.Close() }()

	st2 := NewState(eng2)
	fakeWV2 := NewFakeWebViewBackend()
	st2.Sidebar().SetBackend(fakeWV2)
	pinHost2 := st2.DeepViewPin()

	// Restore workspace pins on startup: strictly dormant, 0 WebViews mounted, 0 queries/wakes!
	reports, err := pinHost2.RestoreWorkspacePins(context.Background(), "ws-alpha", "")
	if err != nil {
		t.Fatalf("RestoreWorkspacePins after restart: %v", err)
	}
	if len(reports) != 1 || reports[0].Availability != model.PinnedViewAvailable || !reports[0].Readable {
		t.Fatalf("unexpected restored reports after restart: %+v", reports)
	}
	if sb2Metrics := st2.Sidebar().Snapshot().Metrics; sb2Metrics.MountedCount != 0 || sb2Metrics.WakeCount != 0 {
		t.Fatalf("startup restore must mount 0 WebViews and trigger 0 wakes: %+v", sb2Metrics)
	}
	restoredPins := st2.Sidebar().PinnedAppsForWorkspace("ws-alpha")
	if len(restoredPins) != 1 || restoredPins[0].PinID != pinned1.PinID || !restoredPins[0].Dormant || restoredPins[0].StatusLabel != model.PinnedViewDormancyLabel {
		t.Fatalf("unexpected SidebarManager restored pins: %+v", restoredPins)
	}

	// Reopen after restart while 100% offline/model-free!
	open2, reopened2, err := pinHost2.ReopenPinnedView(context.Background(), "ws-alpha", pinned1.PinID, "", true)
	if err != nil {
		t.Fatalf("ReopenPinnedView after restart: %v", err)
	}
	if open2 == nil || open2.ViewID == "" || open2.SnapshotID != viewA.Snapshot.SnapshotID || open2.PresentationRev != 1 {
		t.Fatalf("reopened view after restart mismatch: %+v", open2)
	}
	if open2.Selection != nil || open2.LocalDraft != "" {
		t.Fatalf("reopened view must not inherit stale selection or draft: %+v", open2)
	}
	if !strings.Contains(open2.DetailSummary, model.PinnedViewDormancyLabel) || !strings.Contains(open2.DetailSummary, "零后台占用") {
		t.Fatalf("expected fallback summary to show dormant zero-background badge, got %q", open2.DetailSummary)
	}
	if reopened2.QueryExecuted || reopened2.ToolExecuted || reopened2.ReflexExecuted || reopened2.ModelTurns != 0 || reopened2.RulesCreated != 0 || reopened2.NotificationsSent != 0 {
		t.Fatalf("reopen after restart executed side effects: %+v", reopened2)
	}
	m2 := pinHost2.Metrics()
	if m2.QueryCount != 0 || m2.ToolCount != 0 || m2.ReflexCount != 0 || m2.ModelTurns != 0 || m2.RulesCreated != 0 || m2.NotificationsSent != 0 {
		t.Fatalf("pin host metrics recorded forbidden executions: %+v", m2)
	}

	// 5. Verify degraded/no-WebView fallback reopen still succeeds cleanly offline.
	st3 := NewState(eng2) // default UnavailableWebViewBackend{}
	openFallback, _, err := st3.DeepViewPin().ReopenPinnedView(context.Background(), "ws-alpha", pinned1.PinID, "", false)
	if err != nil {
		t.Fatalf("offline fallback reopen failed: %v", err)
	}
	if openFallback == nil || openFallback.Status != ViewStatusDegraded || !strings.Contains(openFallback.DetailSummary, model.PinnedViewDormancyLabel) {
		t.Fatalf("expected clean read-only degraded fallback summary, got %+v", openFallback)
	}
}

func TestGV05_UISidebarPinAppRestoreDedupeRenameReorderAndUnpin(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	eng := startGV05UIEngine(t, dataDir, func() time.Time { return now })
	defer func() { _ = eng.Close() }()

	mainSegID := eng.Snapshot().Segment.SegmentID
	if mainSegID == "" {
		mainSegID = "seg-main"
	}

	v1 := seedGV05UIView(t, eng, "ws-alpha", mainSegID, mainSegID+"#001", "dv-0", "重复标题卡片")
	v2 := seedGV05UIView(t, eng, "ws-alpha", mainSegID, mainSegID+"#002", "dv-0", "重复标题卡片")

	st := NewState(eng)
	st.Sidebar().SetBackend(NewFakeWebViewBackend())
	pinHost := st.DeepViewPin()

	// 1. Test SidebarManager.RestorePinnedApps directly: sanitizes GrantsAuthority=false,
	// deduplicates by (workspace, pin_id), keeps duplicate titles distinct, mounts 0 WebViews!
	st.Sidebar().RestorePinnedApps([]PinnedAppEntry{
		{
			AppID:        DeepViewSideAppID(v1.Definition.DefinitionID),
			Title:        "重复标题卡片",
			PinID:        "gvpin-1",
			WorkspaceID:  "ws-alpha",
			DefinitionID: v1.Definition.DefinitionID,
			SnapshotID:   v1.Snapshot.SnapshotID,
			QueryRef:     &model.PinnedViewQueryRef{ActionName: model.ActionTaskList, GrantsAuthority: true},
			RuleRefs:     []model.PinnedViewRuleNavRef{{RuleID: "rule-1", GrantsAuthority: true}},
			Dormant:      false,
		},
		{
			// Exact duplicate of gvpin-1 -> must be deduplicated
			AppID:        DeepViewSideAppID(v1.Definition.DefinitionID),
			Title:        "重复标题卡片",
			PinID:        "gvpin-1",
			WorkspaceID:  "ws-alpha",
			DefinitionID: v1.Definition.DefinitionID,
			SnapshotID:   v1.Snapshot.SnapshotID,
		},
		{
			// Same title, distinct PinID -> must be preserved!
			AppID:        DeepViewSideAppID(v2.Definition.DefinitionID),
			Title:        "重复标题卡片",
			PinID:        "gvpin-2",
			WorkspaceID:  "ws-alpha",
			DefinitionID: v2.Definition.DefinitionID,
			SnapshotID:   v2.Snapshot.SnapshotID,
		},
	})
	restored := st.Sidebar().PinnedApps()
	if len(restored) != 2 {
		t.Fatalf("expected 2 distinct pins after dedupe (preserving duplicate titles), got %d", len(restored))
	}
	if !restored[0].Dormant || restored[0].QueryRef == nil || restored[0].QueryRef.GrantsAuthority || restored[0].RuleRefs[0].GrantsAuthority {
		t.Fatalf("RestorePinnedApps failed to enforce dormant & non-granting invariants: %+v", restored[0])
	}
	if st.Sidebar().Snapshot().Metrics.MountedCount != 0 {
		t.Fatalf("RestorePinnedApps must never mount WebViews")
	}

	// 2. Pin both via Core, rename with CAS check, reorder, revoke v2 and unpin cleanly.
	p1, err := pinHost.PinDefinition(context.Background(), model.ViewPinRequest{WorkspaceID: "ws-alpha", DefinitionID: v1.Definition.DefinitionID, Label: "重复标题卡片"})
	if err != nil {
		t.Fatalf("PinDefinition v1: %v", err)
	}
	p2, err := pinHost.PinDefinition(context.Background(), model.ViewPinRequest{WorkspaceID: "ws-alpha", DefinitionID: v2.Definition.DefinitionID, Label: "重复标题卡片"})
	if err != nil {
		t.Fatalf("PinDefinition v2: %v", err)
	}

	// Rename p1 with valid version, then reject stale version.
	renamed, err := pinHost.RenamePinnedView(context.Background(), "ws-alpha", p1.PinID, "关键故障看板", p1.Version)
	if err != nil || renamed.Title != "关键故障看板" || renamed.Version != 2 {
		t.Fatalf("RenamePinnedView failed: %+v err=%v", renamed, err)
	}
	if _, err := pinHost.RenamePinnedView(context.Background(), "ws-alpha", p1.PinID, "旧版本覆盖", 1); err == nil {
		t.Fatalf("expected version conflict error on stale rename")
	}

	// Reorder [p2, p1].
	reordered, err := pinHost.ReorderPinnedViews(context.Background(), "ws-alpha", []string{p2.PinID, p1.PinID}, map[string]int64{p1.PinID: renamed.Version, p2.PinID: p2.Version})
	if err != nil || len(reordered) != 2 || reordered[0].PinID != p2.PinID || reordered[1].PinID != p1.PinID {
		t.Fatalf("ReorderPinnedViews failed: %+v err=%v", reordered, err)
	}

	// Revoke v2 -> RestoreWorkspacePins shows unavailable+removable, Reopen fails closed, Unpin removes cleanly.
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	if _, err := eng.RevokeGeneratedViewAccess(owner, core.RevokeViewAccessRequest{
		DefinitionID: v2.Definition.DefinitionID,
		WorkspaceID:  "ws-alpha",
		Reason:       "scope_revoked",
	}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess: %v", err)
	}
	reports, err := pinHost.RestoreWorkspacePins(context.Background(), "ws-alpha", "")
	if err != nil || len(reports) != 2 {
		t.Fatalf("RestoreWorkspacePins after revocation: %+v err=%v", reports, err)
	}
	if reports[0].Entry.PinID != p2.PinID || reports[0].Availability != model.PinnedViewRevoked || !reports[0].Removable {
		t.Fatalf("expected p2 revoked & removable, got %+v", reports[0])
	}
	if _, _, err := pinHost.ReopenPinnedView(context.Background(), "ws-alpha", p2.PinID, "", false); err == nil {
		t.Fatalf("expected ReopenPinnedView to fail closed on revoked entry")
	}
	unpinRes, err := pinHost.UnpinView(context.Background(), "ws-alpha", p2.PinID, nil)
	if err != nil || !unpinRes.Removed || !unpinRes.HistoryPreserved || !unpinRes.RulesPreserved {
		t.Fatalf("expected revoked pin to be cleanly unpinned: %+v err=%v", unpinRes, err)
	}
	remaining := st.Sidebar().PinnedAppsForWorkspace("ws-alpha")
	if len(remaining) != 1 || remaining[0].PinID != p1.PinID {
		t.Fatalf("expected only p1 remaining after unpinning p2, got %+v", remaining)
	}
}
