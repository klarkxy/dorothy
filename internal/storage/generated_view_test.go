package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

func openTestGVStore(t *testing.T, base time.Time) (*Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "gv01.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	st.SetNowFunc(func() time.Time { return base })
	t.Cleanup(func() { _ = st.Close() })
	return st, dbPath
}

func saveTestVerifiedTaskRun(t *testing.T, st *Store, runID, wsID, segID, callerID, turnID string, rows []any, now time.Time) {
	t.Helper()
	rec := model.TemporaryReflexRunRecord{
		Key:         "reflex:" + runID,
		CallerScope: callerID,
		RequestID:   "req-" + runID,
		PayloadHash: "hash-" + runID,
		Result: model.TemporaryReflexResult{
			RunID:      runID,
			Mode:       model.ReflexModeSingle,
			Persistent: false,
			Scheduled:  false,
			Status:     model.ReflexRunSucceeded,
			Source:     callerID,
			CallerKind: model.CallerSegmentAttempt,
			SegmentID:  segID,
			AttemptID:  turnID,
			Steps: []model.ReflexStepReceipt{
				{
					ID:       "step-list-failed",
					Index:    0,
					Kind:     model.ReflexStepKindAction,
					Op:       model.ActionTaskList,
					Status:   model.ReflexStepSucceeded,
					Mutating: false,
					Coverage: &model.ReflexCoverage{
						ScannedRecords: len(rows) + 1,
						MatchedRecords: len(rows),
						TotalKnown:     len(rows) + 1,
						Complete:       true,
						PagesRead:      1,
					},
					Data: map[string]any{
						"workspace_id":     wsID,
						"available_fields": []any{"id", "failure_reason", "last_failed_at"},
						"items":            rows,
					},
				},
			},
			StartedAt:  now,
			FinishedAt: now,
		},
	}
	if _, err := st.SaveReflexRun(rec); err != nil {
		t.Fatalf("SaveReflexRun(%s): %v", runID, err)
	}
}

func TestGV01_1_SameMessageDualCardsWorkspaceIsolationAndRevisionHistory(t *testing.T) {
	day1 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	st, dbPath := openTestGVStore(t, day1)
	fx := deepui.BuildSharedFixtures()

	// 1. Same message, two cards with the IDENTICAL title ("同名卡") must be isolated by BlockID.
	cardASrc := "title = \"同名卡\"\nroot = Metric(\"指标A\", 10)"
	cardBSrc := "title = \"同名卡\"\nroot = Metric(\"指标B\", 20)"
	srcA := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-dual", BlockID: "dv-0"}
	srcB := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-dual", BlockID: "dv-1"}

	resA, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcA,
		RawSource: cardASrc,
		Layout:    deepui.Project(cardASrc, deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(A): %v", err)
	}
	resB, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcB,
		RawSource: cardBSrc,
		Layout:    deepui.Project(cardBSrc, deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(B): %v", err)
	}
	if resA.Definition.DefinitionID == resB.Definition.DefinitionID {
		t.Fatalf("same-message dual cards must get distinct DefinitionIDs, both got %q", resA.Definition.DefinitionID)
	}
	histA, err := st.ResolveHistoricalGeneratedView(srcA)
	if err != nil {
		t.Fatalf("ResolveHistoricalGeneratedView(A): %v", err)
	}
	histB, err := st.ResolveHistoricalGeneratedView(srcB)
	if err != nil {
		t.Fatalf("ResolveHistoricalGeneratedView(B): %v", err)
	}
	if histA.Presentation.Layout.Root.Label != "指标A" || histB.Presentation.Layout.Root.Label != "指标B" {
		t.Fatalf("dual cards mixed up: A=%q B=%q", histA.Presentation.Layout.Root.Label, histB.Presentation.Layout.Root.Label)
	}

	// 2. Different workspaces with identical (segment, message, block) IDs must remain isolated.
	srcBeta := model.GeneratedViewSourceKey{WorkspaceID: "ws-beta", SegmentID: "seg-1", MessageID: "msg-dual", BlockID: "dv-0"}
	betaSrc := "title = \"同名卡\"\nroot = Metric(\"Beta指标\", 99)"
	resBeta, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcBeta,
		RawSource: betaSrc,
		Layout:    deepui.Project(betaSrc, deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(Beta): %v", err)
	}
	if resBeta.Definition.DefinitionID == resA.Definition.DefinitionID {
		t.Fatalf("different workspaces must not share DefinitionID")
	}
	wsAlphaViews, err := st.ListGeneratedViewsByWorkspace("ws-alpha")
	if err != nil || len(wsAlphaViews) != 2 {
		t.Fatalf("expected 2 views in ws-alpha, got %d (err=%v)", len(wsAlphaViews), err)
	}
	wsBetaViews, err := st.ListGeneratedViewsByWorkspace("ws-beta")
	if err != nil || len(wsBetaViews) != 1 || wsBetaViews[0].DefinitionID != resBeta.Definition.DefinitionID {
		t.Fatalf("expected 1 isolated view in ws-beta, got %+v (err=%v)", wsBetaViews, err)
	}

	// 3. Verified result with two presentation revisions + refreshed snapshot:
	//    updating active pointer must NEVER alter historical message snapshot or presentation!
	saveTestVerifiedTaskRun(t, st, "run-day1", "ws-alpha", "seg-main-01", "dot-main", "turn-01", []any{
		map[string]any{"id": "task-101", "workspace_id": "ws-alpha", "failure_reason": "测试失败", "last_failed_at": "2026-12-19 10:00"},
		map[string]any{"id": "task-102", "workspace_id": "ws-alpha", "failure_reason": "测试失败", "last_failed_at": "2026-12-18 14:30"},
		map[string]any{"id": "task-103", "workspace_id": "ws-alpha", "failure_reason": nil, "last_failed_at": "2026-12-17 09:15"},
	}, day1)

	verSrcKey := fx.VersionedResult.SourceKey
	bind1 := model.ViewBindingRequest{
		SourceExecutionID: "run-day1",
		ResultStepID:      "step-list-failed",
		AllowedFields:     []string{"id", "failure_reason", "last_failed_at"},
		WorkspaceID:       verSrcKey.WorkspaceID,
		SegmentID:         verSrcKey.SegmentID,
		TurnID:            "turn-01",
		BlockID:           verSrcKey.BlockID,
		CallerKind:        model.CallerSegmentAttempt,
		CallerID:          "dot-main",
	}
	created, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: verSrcKey,
		RawSource: fx.VersionedResult.Rev1Source,
		Layout:    fx.VersionedResult.Rev1Layout,
		Bindings:  []model.ViewBindingRequest{bind1},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(verified): %v", err)
	}
	if !created.Snapshot.IsVerified() || !created.Snapshot.IsRefreshable() {
		t.Fatalf("expected verified & refreshable snapshot, got %+v", created.Snapshot)
	}
	if len(created.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("expected 3 rows in snap v1, got %d", len(created.Snapshot.ProjectedRows))
	}

	// Append presentation rev 2 with optimistic CAS.
	expV1 := created.ActivePointer.PointerVersion
	rev2, ptr2, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID:           created.Definition.DefinitionID,
		ExpectedPointerVersion: &expV1,
		RawSource:              fx.VersionedResult.Rev2Source,
		Layout:                 fx.VersionedResult.Rev2Layout,
		ChangeSummary:          "sort by last_failed_at desc",
		CreatedBy:              "owner",
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision(rev2): %v", err)
	}
	if rev2.Revision != 2 || ptr2.ActivePresentationRev != 2 || ptr2.PointerVersion != 2 {
		t.Fatalf("unexpected rev2/ptr2: rev=%d ptr=%+v", rev2.Revision, ptr2)
	}

	// Stale CAS attempt using expV1 must fail with ErrObjectVersionConflict.
	if _, _, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID:           created.Definition.DefinitionID,
		ExpectedPointerVersion: &expV1,
		RawSource:              fx.VersionedResult.Rev2Source,
		Layout:                 fx.VersionedResult.Rev2Layout,
	}); !errors.Is(err, ErrObjectVersionConflict) {
		t.Fatalf("expected ErrObjectVersionConflict on stale CAS, got %v", err)
	}

	// Append refreshed factual snapshot v2 on day 2.
	st.SetNowFunc(func() time.Time { return day2 })
	saveTestVerifiedTaskRun(t, st, "run-day2", "ws-alpha", "seg-main-01", "dot-main", "turn-02", []any{
		map[string]any{"id": "task-101", "workspace_id": "ws-alpha", "failure_reason": "测试失败", "last_failed_at": "2026-12-19 10:00"},
		map[string]any{"id": "task-102", "workspace_id": "ws-alpha", "failure_reason": "测试失败", "last_failed_at": "2026-12-18 14:30"},
	}, day2)
	bind2 := bind1
	bind2.SourceExecutionID = "run-day2"
	bind2.TurnID = "turn-02"
	expV2 := ptr2.PointerVersion
	snap2, ptr3, err := st.AppendResultSnapshot(AppendResultSnapshotRequest{
		DefinitionID:              created.Definition.DefinitionID,
		CompatiblePresentationRev: 2,
		ExpectedPointerVersion:    &expV2,
		Bindings:                  []model.ViewBindingRequest{bind2},
		RequireVerified:           true,
	})
	if err != nil {
		t.Fatalf("AppendResultSnapshot(snap2): %v", err)
	}
	if snap2.SnapshotID == created.Snapshot.SnapshotID || len(snap2.ProjectedRows) != 2 || ptr3.ActiveSnapshotID != snap2.SnapshotID {
		t.Fatalf("unexpected snap2/ptr3: snap2=%+v ptr3=%+v", snap2, ptr3)
	}

	// Independent read interfaces:
	// - Historical read MUST still resolve to original Rev 1 and original Snap 1 (3 rows)!
	// - Active read MUST resolve to Rev 2 and Snap 2 (2 rows)!
	histView, err := st.ResolveHistoricalGeneratedView(verSrcKey)
	if err != nil {
		t.Fatalf("ResolveHistoricalGeneratedView: %v", err)
	}
	if histView.Mode != model.GeneratedViewReadHistorical || !histView.OfflineReadable {
		t.Fatalf("unexpected historical read mode: %+v", histView)
	}
	if histView.Presentation.Revision != 1 || histView.Snapshot.SnapshotID != created.Snapshot.SnapshotID || len(histView.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("historical message drifted after active update! rev=%d snap=%s rows=%d",
			histView.Presentation.Revision, histView.Snapshot.SnapshotID, len(histView.Snapshot.ProjectedRows))
	}

	activeView, err := st.ResolveActiveGeneratedViewBySource(verSrcKey)
	if err != nil {
		t.Fatalf("ResolveActiveGeneratedViewBySource: %v", err)
	}
	if activeView.Mode != model.GeneratedViewReadActive || !activeView.OfflineReadable {
		t.Fatalf("unexpected active read mode: %+v", activeView)
	}
	if activeView.Presentation.Revision != 2 || activeView.Snapshot.SnapshotID != snap2.SnapshotID || len(activeView.Snapshot.ProjectedRows) != 2 {
		t.Fatalf("active pointer did not advance: rev=%d snap=%s rows=%d",
			activeView.Presentation.Revision, activeView.Snapshot.SnapshotID, len(activeView.Snapshot.ProjectedRows))
	}

	// Rollback active presentation back to rev 1 without mutating snap2 or historical binding.
	expV3 := ptr3.PointerVersion
	ptr4, err := st.SwitchActivePresentationRevision(created.Definition.DefinitionID, &expV3, 1)
	if err != nil {
		t.Fatalf("SwitchActivePresentationRevision(1): %v", err)
	}
	if ptr4.ActivePresentationRev != 1 || ptr4.ActiveSnapshotID != snap2.SnapshotID {
		t.Fatalf("rollback must only switch presentation rev, got %+v", ptr4)
	}

	// Verify offline durability across Store close + reopen.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open(%q): %v", dbPath, err)
	}
	defer func() { _ = reopened.Close() }()

	offlineHist, err := reopened.ResolveHistoricalGeneratedView(verSrcKey)
	if err != nil || offlineHist.Snapshot.SnapshotID != created.Snapshot.SnapshotID || len(offlineHist.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("offline historical read failed after reopen: err=%v snap=%+v", err, offlineHist.Snapshot)
	}
	revs, err := reopened.ListGeneratedViewDefinitionRevisions(created.Definition.DefinitionID)
	if err != nil || len(revs) != 2 {
		t.Fatalf("expected 2 revisions persisted across reopen, got %d (err=%v)", len(revs), err)
	}
	snaps, err := reopened.ListGeneratedViewSnapshots(created.Definition.DefinitionID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots persisted across reopen, got %d (err=%v)", len(snaps), err)
	}
}

func TestGV01_StreamKeyOneTimeMigration(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st, _ := openTestGVStore(t, now)

	sk := model.GeneratedViewStreamKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", TurnID: "turn-7", BlockIndex: 0}
	final1 := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-7", BlockID: "dv-0"}
	final2 := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-8", BlockID: "dv-0"}

	mig, migratedNow, err := st.MigrateGeneratedViewStreamKey(sk, final1, "gvdef-1")
	if err != nil || !migratedNow || !mig.FinalSourceKey.Equal(final1) {
		t.Fatalf("first migration failed: mig=%+v now=%v err=%v", mig, migratedNow, err)
	}
	// Duplicate completion call for identical target is idempotent.
	mig2, migratedNow2, err := st.MigrateGeneratedViewStreamKey(sk, final1, "gvdef-1")
	if err != nil || migratedNow2 || !mig2.FinalSourceKey.Equal(final1) {
		t.Fatalf("duplicate idempotent migration failed: mig=%+v now=%v err=%v", mig2, migratedNow2, err)
	}
	// Conflicting migration target must fail closed.
	if _, _, err := st.MigrateGeneratedViewStreamKey(sk, final2, "gvdef-2"); !errors.Is(err, ErrStreamMigrationConflict) {
		t.Fatalf("expected ErrStreamMigrationConflict, got %v", err)
	}
}

func TestGV01_2_ForgedExecutionIDAndFailClosedPersistence(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st, _ := openTestGVStore(t, now)
	layout := deepui.Project(`title = "静态卡"`+"\n"+`root = Metric("总数", 42)`, deepui.ProjectOptions{})

	// 1. Forged execution ID not in reflex_runs can NEVER become host_verified.
	srcForged := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-forged", BlockID: "dv-0"}
	resForged, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcForged,
		Provenance: model.GeneratedViewProvenance{
			TrustLevel: model.ViewTrustHostVerified, // spoofed claim must be ignored
			CallerKind: model.CallerSegmentAttempt,
			CallerID:   "dot-main",
		},
		Layout: layout,
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "forged-exec-id-999",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id"},
			WorkspaceID:       "ws-alpha",
			SegmentID:         "seg-1",
			TurnID:            "turn-1",
			BlockID:           "dv-0",
			CallerKind:        model.CallerSegmentAttempt,
			CallerID:          "dot-main",
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(forged): %v", err)
	}
	if resForged.Snapshot.IsVerified() || resForged.Snapshot.IsRefreshable() || resForged.Snapshot.TrustLevel == model.ViewTrustHostVerified || resForged.Snapshot.SourceExecutionID != "" {
		t.Fatalf("forged execution ID must degrade to unverified static snapshot, got %+v", resForged.Snapshot)
	}
	if resForged.Snapshot.DegradeReason == "" {
		t.Fatalf("expected degrade reason for forged execution ID")
	}

	// 2. Spoofed Provenance TrustLevel on a static card (0 bindings) must stay model_static.
	srcStatic := model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-static", BlockID: "dv-0"}
	resStatic, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey:  srcStatic,
		Provenance: model.GeneratedViewProvenance{TrustLevel: model.ViewTrustHostVerified},
		Layout:     layout,
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(static): %v", err)
	}
	if resStatic.Snapshot.TrustLevel != model.ViewTrustModelStatic || resStatic.Definition.Provenance.TrustLevel != model.ViewTrustModelStatic {
		t.Fatalf("spoofed trust level leaked into static view: def=%q snap=%q", resStatic.Definition.Provenance.TrustLevel, resStatic.Snapshot.TrustLevel)
	}

	// 3. Cross-workspace binding (card in ws-beta trying to bind a run from ws-alpha) must degrade.
	saveTestVerifiedTaskRun(t, st, "run-alpha-only", "ws-alpha", "seg-1", "dot-main", "turn-1", []any{
		map[string]any{"id": "task-1", "workspace_id": "ws-alpha", "failure_reason": "测试失败"},
	}, now)
	srcCrossWS := model.GeneratedViewSourceKey{WorkspaceID: "ws-beta", SegmentID: "seg-1", MessageID: "msg-cross", BlockID: "dv-0"}
	resCross, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcCrossWS,
		Layout:    layout,
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-alpha-only",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id"},
			WorkspaceID:       "ws-alpha", // mismatched with ws-beta card!
			SegmentID:         "seg-1",
			TurnID:            "turn-1",
			BlockID:           "dv-0",
			CallerKind:        model.CallerSegmentAttempt,
			CallerID:          "dot-main",
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(cross-ws): %v", err)
	}
	if resCross.Snapshot.IsVerified() || resCross.Snapshot.DegradeReason != "binding_workspace_source_mismatch" {
		t.Fatalf("cross-workspace binding must degrade fail-closed, got %+v", resCross.Snapshot)
	}

	// 4. Duplicate block bindings must degrade fail-closed.
	validBind := model.ViewBindingRequest{
		SourceExecutionID: "run-alpha-only",
		ResultStepID:      "step-list-failed",
		AllowedFields:     []string{"id"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         "seg-1",
		TurnID:            "turn-1",
		BlockID:           "dv-dup",
		CallerKind:        model.CallerSegmentAttempt,
		CallerID:          "dot-main",
	}
	resDup, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-dup", BlockID: "dv-dup"},
		Layout:    layout,
		Bindings:  []model.ViewBindingRequest{validBind, validBind},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(dup): %v", err)
	}
	if resDup.Snapshot.IsVerified() || resDup.Snapshot.DegradeReason != "duplicate_block_binding" {
		t.Fatalf("duplicate block bindings must fail closed, got %+v", resDup.Snapshot)
	}

	// 5. Unknown schema version fails closed with ErrUnsupportedViewSchema.
	badLayout := layout
	badLayout.SchemaVersion = 99
	if _, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-v99", BlockID: "dv-0"},
		Layout:    badLayout,
	}); !errors.Is(err, ErrUnsupportedViewSchema) {
		t.Fatalf("expected ErrUnsupportedViewSchema, got %v", err)
	}

	// 6. AppendResultSnapshot with RequireVerified=true rejects forged execution ID.
	if _, _, err := st.AppendResultSnapshot(AppendResultSnapshotRequest{
		DefinitionID:    resStatic.Definition.DefinitionID,
		RequireVerified: true,
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "forged-refresh-id",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id"},
			WorkspaceID:       "ws-alpha",
			SegmentID:         "seg-1",
			TurnID:            "turn-9",
			BlockID:           "dv-0",
			CallerKind:        model.CallerSegmentAttempt,
			CallerID:          "dot-main",
		}},
	}); !errors.Is(err, ErrUnverifiedExecutionClaim) {
		t.Fatalf("expected ErrUnverifiedExecutionClaim, got %v", err)
	}

	// 7. Mutating reflex run and dry-run reflex run cannot obtain host_verified.
	_, err = st.SaveReflexRun(model.TemporaryReflexRunRecord{
		Key:         "reflex:run-mutating",
		CallerScope: "dot-main",
		RequestID:   "req-mut",
		PayloadHash: "hash-mut",
		Result: model.TemporaryReflexResult{
			RunID:      "run-mutating",
			Mode:       model.ReflexModeSingle,
			Status:     model.ReflexRunSucceeded,
			Source:     "dot-main",
			CallerKind: model.CallerSegmentAttempt,
			SegmentID:  "seg-1",
			AttemptID:  "turn-1",
			Steps: []model.ReflexStepReceipt{{
				ID:       "step-mut",
				Op:       model.ActionTaskUpdate,
				Status:   model.ReflexStepSucceeded,
				Mutating: true,
				Data:     map[string]any{"workspace_id": "ws-alpha", "available_fields": []any{"id"}, "items": []any{}},
			}},
			FinishedAt: now,
		},
	})
	if err != nil {
		t.Fatalf("SaveReflexRun(mutating): %v", err)
	}
	resMut, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "msg-mut", BlockID: "dv-0"},
		Layout:    layout,
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-mutating",
			ResultStepID:      "step-mut",
			AllowedFields:     []string{"id"},
			WorkspaceID:       "ws-alpha",
			SegmentID:         "seg-1",
			TurnID:            "turn-1",
			BlockID:           "dv-0",
			CallerKind:        model.CallerSegmentAttempt,
			CallerID:          "dot-main",
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedView(mut): %v", err)
	}
	if resMut.Snapshot.IsVerified() {
		t.Fatalf("mutating execution must never obtain host_verified: %+v", resMut.Snapshot)
	}

	// 8. Duplicate CreateGeneratedView for an already-anchored SourceKey fails with ErrAlreadyExists.
	if _, err := st.CreateGeneratedView(CreateGeneratedViewRequest{
		SourceKey: srcStatic,
		Layout:    layout,
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on duplicate source key, got %v", err)
	}

	// 9. Draft presentation revision (Activate=false) does not move ActivePresentationRev.
	activateFalse := false
	draftRev, ptrDraft, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID:  resStatic.Definition.DefinitionID,
		Layout:        layout,
		ChangeSummary: "draft candidate",
		Activate:      &activateFalse,
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision(draft): %v", err)
	}
	if draftRev.Revision != 2 || ptrDraft.ActivePresentationRev != 1 || ptrDraft.LatestPresentationRev != 2 {
		t.Fatalf("draft revision unexpectedly moved active rev: rev=%d ptr=%+v", draftRev.Revision, ptrDraft)
	}
}
