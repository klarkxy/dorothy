package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

func seedGV05TestView(t *testing.T, st *Store, ws, seg, msg, block, title string, verifiedExecID string) CreateGeneratedViewResult {
	t.Helper()
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return now })

	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: ws,
		SegmentID:   seg,
		MessageID:   msg,
		BlockID:     block,
	}
	layout := model.NormalizedViewLayout{
		SchemaVersion:   model.GeneratedViewSchemaVersion,
		Title:           title,
		RedactedSummary: "摘要：" + title,
		Root: &model.ProjectedNode{
			NodeID:   "root",
			StableID: true,
			Type:     model.ProjectedNodeStack,
			Children: []model.ProjectedNode{
				{
					NodeID:   "tbl_tasks",
					StableID: true,
					Type:     model.ProjectedNodeTable,
					Sortable: true,
					Columns: []model.ProjectedTableColumn{
						{Key: "id", Label: "ID", Sortable: true},
						{Key: "reason", Label: "原因", Filterable: true},
					},
				},
			},
		},
	}

	req := CreateGeneratedViewRequest{
		SourceKey: srcKey,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: model.CallerOwnerClient,
			CallerID:   "owner",
		},
		RawSource: `root = Stack([Text("` + title + `")])`,
		Layout:    layout,
		CreatedBy: "owner",
	}

	if verifiedExecID != "" {
		runRec := model.TemporaryReflexRunRecord{
			CallerScope: "owner",
			UpdatedAt:   now,
			Result: model.TemporaryReflexResult{
				RunID:      verifiedExecID,
				CallerKind: model.CallerOwnerClient,
				Source:     "owner",
				SegmentID:  seg,
				FinishedAt: now,
				Steps: []model.ReflexStepReceipt{
					{
						ID:       "step-1",
						Op:       model.ActionTaskList,
						Mutating: false,
						Status:   model.ReflexStepSucceeded,
						Data: map[string]any{
							"workspace_id": ws,
							"items": []any{
								map[string]any{"id": "task-1", "workspace_id": ws, "reason": "test_failure"},
							},
						},
					},
				},
			},
		}
		runRec.Key = "reflex:" + verifiedExecID
		if _, err := st.SaveReflexRun(runRec); err != nil {
			t.Fatalf("SaveReflexRun: %v", err)
		}
		req.Bindings = []model.ViewBindingRequest{
			{
				SourceExecutionID: verifiedExecID,
				ResultStepID:      "step-1",
				AllowedFields:     []string{"id", "reason"},
				WorkspaceID:       ws,
				SegmentID:         seg,
				BlockID:           block,
				CallerKind:        model.CallerOwnerClient,
				CallerID:          "owner",
			},
		}
	}

	res, err := st.CreateGeneratedView(req)
	if err != nil {
		t.Fatalf("CreateGeneratedView(%s/%s): %v", ws, block, err)
	}
	return res
}

func TestGV05_StoragePinAtomicAndIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_atomic.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	view := seedGV05TestView(t, st, "ws-alpha", "seg-main", "seg-main#001", "dv-0", "最近七天失败任务", "run-gv05-1")

	entry1, created1, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: view.Definition.DefinitionID,
		Label:        "失败任务总览",
		Preferences: model.PinnedViewPreferences{
			SortColumn:   "reason",
			SortAsc:      true,
			FilterColumn: "reason",
			FilterValue:  "test_failure",
			ActiveTab:    1,
		},
		RuleRefs: []model.PinnedViewRuleNavRef{
			{RuleID: "rule-0001", RuleName: "每日早八点汇总", GrantsAuthority: true}, // must be forced false
		},
		PinnedBy: "owner",
	})
	if err != nil {
		t.Fatalf("PinGeneratedView #1: %v", err)
	}
	if !created1 {
		t.Fatalf("expected created=true on first pin")
	}
	if !entry1.Dormant {
		t.Fatalf("expected Dormant=true")
	}
	if entry1.Capability != model.PinnedViewRefreshable {
		t.Fatalf("expected Capability=refreshable, got %q", entry1.Capability)
	}
	if entry1.QueryRef == nil || entry1.QueryRef.GrantsAuthority {
		t.Fatalf("expected non-nil non-granting QueryRef, got %+v", entry1.QueryRef)
	}
	if len(entry1.RuleRefs) != 1 || entry1.RuleRefs[0].GrantsAuthority {
		t.Fatalf("expected RuleRefs[0].GrantsAuthority=false, got %+v", entry1.RuleRefs)
	}

	// Repeat pin must be idempotent and keep a single unique entry.
	entry2, created2, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: view.Definition.DefinitionID,
		Label:        "失败任务总览",
		Preferences:  entry1.Preferences,
		RuleRefs:     entry1.RuleRefs,
		PinnedBy:     "owner",
	})
	if err != nil {
		t.Fatalf("PinGeneratedView #2: %v", err)
	}
	if created2 {
		t.Fatalf("expected created=false on duplicate pin")
	}
	if entry2.PinID != entry1.PinID || entry2.Version != entry1.Version {
		t.Fatalf("repeat pin mutated identity/version: %+v vs %+v", entry2, entry1)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen bbolt store to verify full durability across restart.
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()

	list, corrupted, err := st2.ListPinnedGeneratedViews("ws-alpha")
	if err != nil {
		t.Fatalf("ListPinnedGeneratedViews: %v", err)
	}
	if len(corrupted) != 0 {
		t.Fatalf("unexpected corrupted records: %+v", corrupted)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 unique pin after restart, got %d", len(list))
	}
	got := list[0]
	if got.PinID != entry1.PinID || got.DefinitionID != view.Definition.DefinitionID || got.SnapshotID != view.Snapshot.SnapshotID {
		t.Fatalf("restored pin mismatch: %+v", got)
	}
	if got.Preferences.FilterValue != "test_failure" || got.Preferences.SortColumn != "reason" || !got.Dormant {
		t.Fatalf("restored preferences/dormancy mismatch: %+v", got)
	}
}

func TestGV05_StorageSimulatedWriteInterruptionNoHalfRecord(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_fault.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	view := seedGV05TestView(t, st, "ws-alpha", "seg-main", "seg-main#001", "dv-0", "中断测试卡", "")

	stages := []string{"after_put_entry", "after_put_def_index", "after_put_order"}
	for _, failStage := range stages {
		st.setPinTxFaultHook(func(op, stage string) error {
			if op == "pin" && stage == failStage {
				return errors.New("simulated power loss at " + stage)
			}
			return nil
		})
		_, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
			WorkspaceID:  "ws-alpha",
			DefinitionID: view.Definition.DefinitionID,
			Label:        "中断测试",
		})
		if err == nil {
			t.Fatalf("expected simulated fault error at stage %s", failStage)
		}

		// Verify ZERO half-records in ANY pin bucket!
		_ = st.db.View(func(tx *bbolt.Tx) error {
			for _, bName := range [][]byte{bucketGeneratedViewPins, bucketGeneratedViewPinByDef, bucketGeneratedViewPinOrder} {
				if b := tx.Bucket(bName); b != nil {
					count := 0
					_ = b.ForEach(func(_, _ []byte) error {
						count++
						return nil
					})
					if count != 0 {
						t.Fatalf("stage %s left %d half-records in bucket %s", failStage, count, string(bName))
					}
				}
			}
			return nil
		})
	}
	st.setPinTxFaultHook(nil)

	// Clean pin succeeds after fault clears.
	entry, created, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: view.Definition.DefinitionID,
		Label:        "恢复后正常固定",
	})
	if err != nil || !created {
		t.Fatalf("PinGeneratedView after fault clear: created=%v err=%v", created, err)
	}

	// Simulate interrupted unpin: entry & indexes must remain completely intact!
	st.setPinTxFaultHook(func(op, stage string) error {
		if op == "unpin" && stage == "after_delete_entry" {
			return errors.New("simulated crash mid-unpin")
		}
		return nil
	})
	if _, _, err := st.UnpinGeneratedView("ws-alpha", entry.PinID, &entry.Version); err == nil {
		t.Fatalf("expected simulated fault on unpin")
	}
	st.setPinTxFaultHook(nil)

	stillThere, ok, err := st.GetPinnedGeneratedView("ws-alpha", entry.PinID)
	if err != nil || !ok || stillThere.PinID != entry.PinID {
		t.Fatalf("rolled-back unpin corrupted existing entry: ok=%v err=%v", ok, err)
	}
	_ = st.Close()
}

func TestGV05_StorageCrossWorkspaceDuplicateTitlesAndVersionConflict(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_ws_cas.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	v1 := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#001", "dv-0", "失败任务看板", "")
	v2 := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#002", "dv-0", "失败任务看板", "")
	vOther := seedGV05TestView(t, st, "ws-b", "seg-b", "seg-b#001", "dv-0", "另一个项目看板", "")

	// Same title on two distinct cards yields two distinct PinIDs.
	p1, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-a", DefinitionID: v1.Definition.DefinitionID, Label: "失败任务看板"})
	if err != nil {
		t.Fatalf("pin v1: %v", err)
	}
	p2, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-a", DefinitionID: v2.Definition.DefinitionID, Label: "失败任务看板"})
	if err != nil {
		t.Fatalf("pin v2: %v", err)
	}
	if p1.PinID == p2.PinID {
		t.Fatalf("same title must NOT collide PinID: %q", p1.PinID)
	}
	pOther, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-b", DefinitionID: vOther.Definition.DefinitionID})
	if err != nil {
		t.Fatalf("pin vOther: %v", err)
	}

	// Cross-workspace pin/get/rename/reorder/unpin must fail closed.
	if _, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-b", DefinitionID: v1.Definition.DefinitionID}); !errors.Is(err, ErrPinCrossWorkspace) {
		t.Fatalf("expected ErrPinCrossWorkspace pinning ws-a def into ws-b, got %v", err)
	}
	if _, ok, err := st.GetPinnedGeneratedView("ws-b", p1.PinID); err != nil || ok {
		t.Fatalf("cross-workspace GetPinnedGeneratedView leaked: ok=%v err=%v", ok, err)
	}
	if _, err := st.RenamePinnedGeneratedView("ws-b", p1.PinID, "越权改名", p1.Version); !errors.Is(err, ErrPinCrossWorkspace) {
		t.Fatalf("expected ErrPinCrossWorkspace on rename, got %v", err)
	}
	if _, err := st.ReorderPinnedGeneratedViews("ws-b", []string{pOther.PinID, p1.PinID}, nil); !errors.Is(err, ErrPinCrossWorkspace) {
		t.Fatalf("expected ErrPinCrossWorkspace on reorder, got %v", err)
	}
	if _, _, err := st.UnpinGeneratedView("ws-b", p1.PinID, nil); !errors.Is(err, ErrPinCrossWorkspace) {
		t.Fatalf("expected ErrPinCrossWorkspace on unpin, got %v", err)
	}

	// Optimistic CAS version conflict on rename, reorder, and unpin.
	renamed, err := st.RenamePinnedGeneratedView("ws-a", p1.PinID, "失败任务·一", p1.Version)
	if err != nil || renamed.Version != 2 {
		t.Fatalf("rename v1->v2 failed: %+v err=%v", renamed, err)
	}
	var conflict *VersionConflictError
	if _, err := st.RenamePinnedGeneratedView("ws-a", p1.PinID, "旧版本覆盖", 1); !errors.As(err, &conflict) {
		t.Fatalf("expected VersionConflictError on stale rename, got %v", err)
	}
	if _, err := st.ReorderPinnedGeneratedViews("ws-a", []string{p2.PinID, p1.PinID}, map[string]int64{p1.PinID: 1}); !errors.As(err, &conflict) {
		t.Fatalf("expected VersionConflictError on stale reorder, got %v", err)
	}
	staleVer := int64(1)
	if _, _, err := st.UnpinGeneratedView("ws-a", p1.PinID, &staleVer); !errors.As(err, &conflict) {
		t.Fatalf("expected VersionConflictError on stale unpin, got %v", err)
	}

	// Valid reorder succeeds.
	reordered, err := st.ReorderPinnedGeneratedViews("ws-a", []string{p2.PinID, p1.PinID}, map[string]int64{p1.PinID: 2, p2.PinID: 1})
	if err != nil {
		t.Fatalf("ReorderPinnedGeneratedViews: %v", err)
	}
	if len(reordered) != 2 || reordered[0].PinID != p2.PinID || reordered[1].PinID != p1.PinID {
		t.Fatalf("unexpected reorder result: %+v", reordered)
	}
}

func TestGV05_StorageCorruptedEntryIsolatedAndRemovable(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_corrupt.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	v1 := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#001", "dv-0", "健康卡", "")
	v2 := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#002", "dv-0", "即将损坏卡", "")
	p1, _, _ := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-a", DefinitionID: v1.Definition.DefinitionID})
	p2, _, _ := st.PinGeneratedView(PinGeneratedViewStorageRequest{WorkspaceID: "ws-a", DefinitionID: v2.Definition.DefinitionID})

	// Inject corrupted JSON directly into p2's record.
	if err := st.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketGeneratedViewPins).Put(pinStorageKey("ws-a", p2.PinID), []byte("{corrupted-json"))
	}); err != nil {
		t.Fatalf("inject corruption: %v", err)
	}

	valid, corrupted, err := st.ListPinnedGeneratedViews("ws-a")
	if err != nil {
		t.Fatalf("ListPinnedGeneratedViews: %v", err)
	}
	if len(valid) != 1 || valid[0].PinID != p1.PinID {
		t.Fatalf("expected healthy p1 preserved, got %+v", valid)
	}
	if len(corrupted) != 1 || corrupted[0].PinID != p2.PinID {
		t.Fatalf("expected 1 corrupted record for p2, got %+v", corrupted)
	}

	// Corrupted item must still be cleanly removable!
	_, existed, err := st.UnpinGeneratedView("ws-a", p2.PinID, nil)
	if err != nil || !existed {
		t.Fatalf("expected corrupted entry to be removable, existed=%v err=%v", existed, err)
	}
	valid2, corrupted2, err := st.ListPinnedGeneratedViews("ws-a")
	if err != nil || len(valid2) != 1 || len(corrupted2) != 0 {
		t.Fatalf("after removing corrupted pin: valid=%d corrupted=%d err=%v", len(valid2), len(corrupted2), err)
	}
}

func TestGV05_StorageOrphanCleanupProtectsHistoryPinnedAndEvidence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_cleanup.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// rev1/snap1 = historical binding (protected!)
	v := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#001", "dv-0", "版本清理测试", "run-ev-1")
	defID := v.Definition.DefinitionID
	snap1 := v.Snapshot.SnapshotID

	// rev2/snap2 = pinned (protected!)
	layout2 := v.Definition.Layout
	layout2.Title = "修订2-固定"
	rev2, _, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID: defID,
		Layout:       layout2,
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision rev2: %v", err)
	}
	snap2, _, err := st.AppendResultSnapshot(AppendResultSnapshotRequest{
		DefinitionID:              defID,
		CompatiblePresentationRev: rev2.Revision,
	})
	if err != nil {
		t.Fatalf("AppendResultSnapshot snap2: %v", err)
	}
	if _, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
		WorkspaceID:     "ws-a",
		DefinitionID:    defID,
		PresentationRev: rev2.Revision,
		SnapshotID:      snap2.SnapshotID,
		Label:           "固定修订2",
	}); err != nil {
		t.Fatalf("PinGeneratedView rev2: %v", err)
	}

	// rev3/snap3 = unreferenced orphan (MUST be deleted!)
	layout3 := v.Definition.Layout
	layout3.Title = "修订3-孤立"
	rev3, _, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID: defID,
		Layout:       layout3,
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision rev3: %v", err)
	}
	snap3, _, err := st.AppendResultSnapshot(AppendResultSnapshotRequest{
		DefinitionID:              defID,
		CompatiblePresentationRev: rev3.Revision,
	})
	if err != nil {
		t.Fatalf("AppendResultSnapshot snap3: %v", err)
	}

	// rev4/snap4 = active pointer (protected!)
	layout4 := v.Definition.Layout
	layout4.Title = "修订4-活动"
	rev4, _, err := st.AppendPresentationRevision(AppendPresentationRevisionRequest{
		DefinitionID: defID,
		Layout:       layout4,
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision rev4: %v", err)
	}
	snap4, _, err := st.AppendResultSnapshot(AppendResultSnapshotRequest{
		DefinitionID:              defID,
		CompatiblePresentationRev: rev4.Revision,
	})
	if err != nil {
		t.Fatalf("AppendResultSnapshot snap4: %v", err)
	}

	rep, err := st.CleanupOrphanGeneratedViewRevisions("ws-a")
	if err != nil {
		t.Fatalf("CleanupOrphanGeneratedViewRevisions: %v", err)
	}
	if len(rep.DeletedRevisionKeys) != 1 || rep.DeletedRevisionKeys[0] != string(defRevKey(defID, rev3.Revision)) {
		t.Fatalf("expected ONLY rev3 deleted, got %+v", rep.DeletedRevisionKeys)
	}
	if len(rep.DeletedSnapshotIDs) != 1 || rep.DeletedSnapshotIDs[0] != snap3.SnapshotID {
		t.Fatalf("expected ONLY snap3 deleted, got %+v", rep.DeletedSnapshotIDs)
	}

	// Verify rev1/snap1 (history + evidence), rev2/snap2 (pinned), rev4/snap4 (active) all survive!
	for _, keepRev := range []int64{1, rev2.Revision, rev4.Revision} {
		if _, ok, err := st.GetGeneratedViewDefinitionRevision(defID, keepRev); err != nil || !ok {
			t.Fatalf("protected rev %d was unexpectedly deleted (ok=%v err=%v)", keepRev, ok, err)
		}
	}
	for _, keepSnap := range []string{snap1, snap2.SnapshotID, snap4.SnapshotID} {
		if _, ok, err := st.GetGeneratedViewSnapshot(keepSnap); err != nil || !ok {
			t.Fatalf("protected snapshot %s was unexpectedly deleted (ok=%v err=%v)", keepSnap, ok, err)
		}
	}
}

func TestGV05_StorageUnpinPreservesHistoryAndReflexRules(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gv05_unpin_keep.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	v := seedGV05TestView(t, st, "ws-a", "seg-a", "seg-a#001", "dv-0", "保留历史与规则", "")
	rule, err := st.CreateReflexRule(model.ReflexRule{
		Name:    "每日失败任务提醒",
		Scope:   model.ReflexScopeSpec{Workspace: "ws-a"},
		Status:  model.ReflexRuleEnabled,
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatalf("CreateReflexRule: %v", err)
	}

	pin, _, err := st.PinGeneratedView(PinGeneratedViewStorageRequest{
		WorkspaceID:  "ws-a",
		DefinitionID: v.Definition.DefinitionID,
		RuleRefs:     []model.PinnedViewRuleNavRef{{RuleID: rule.ID, RuleName: rule.Name}},
	})
	if err != nil {
		t.Fatalf("PinGeneratedView: %v", err)
	}

	if _, existed, err := st.UnpinGeneratedView("ws-a", pin.PinID, &pin.Version); err != nil || !existed {
		t.Fatalf("UnpinGeneratedView: existed=%v err=%v", existed, err)
	}

	// Historical view must remain intact.
	hist, err := st.ResolveHistoricalGeneratedView(v.Definition.SourceKey)
	if err != nil || hist.Snapshot.SnapshotID != v.Snapshot.SnapshotID {
		t.Fatalf("historical view damaged by unpin: %+v err=%v", hist, err)
	}
	// Reflex rule must remain intact and enabled.
	gotRule, ok, err := st.GetReflexRule(rule.ID)
	if err != nil || !ok || gotRule.Status != model.ReflexRuleEnabled {
		t.Fatalf("reflex rule damaged by unpin: ok=%v rule=%+v err=%v", ok, gotRule, err)
	}
}
