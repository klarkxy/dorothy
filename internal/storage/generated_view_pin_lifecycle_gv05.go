package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

// UnpinGeneratedView atomically removes a pinned shortcut entry and its index
// entries in workspaceID. It NEVER deletes historical message bindings,
// definitions, snapshots, or persistent reflex rules (GV-05 step 3, GV-05-2).
// Corrupted entries can also be cleanly removed when expectedVersion is nil.
func (s *Store) UnpinGeneratedView(workspaceID, pinID string, expectedVersion *int64) (model.PinnedGeneratedViewEntry, bool, error) {
	if s == nil || s.db == nil {
		return model.PinnedGeneratedViewEntry{}, false, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	if ws == "" || pid == "" {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: workspace_id and pin_id are required", ErrInvalidGeneratedView)
	}

	var removed model.PinnedGeneratedViewEntry
	var existed bool

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bPins := tx.Bucket(bucketGeneratedViewPins)
		bByDef := tx.Bucket(bucketGeneratedViewPinByDef)
		bOrder := tx.Bucket(bucketGeneratedViewPinOrder)
		if bPins == nil {
			return nil
		}

		key := pinStorageKey(ws, pid)
		raw := bPins.Get(key)
		if raw == nil {
			if otherWS, exists := findPinWorkspaceTx(bPins, pid); exists && otherWS != ws {
				return fmt.Errorf("%w: pin %q belongs to workspace %q, not %q", ErrPinCrossWorkspace, pid, otherWS, ws)
			}
			return nil
		}

		var rec model.PinnedGeneratedViewEntry
		if err := json.Unmarshal(raw, &rec); err != nil {
			// Corrupted entry: allow clean removal unless caller demanded an exact version.
			if expectedVersion != nil {
				return &VersionConflictError{
					Object:          "generated_view_pin",
					TargetID:        pid,
					ExpectedVersion: *expectedVersion,
					CurrentVersion:  0,
				}
			}
			rec = model.PinnedGeneratedViewEntry{PinID: pid, WorkspaceID: ws}
		} else {
			if expectedVersion != nil && rec.Version != *expectedVersion {
				return &VersionConflictError{
					Object:          "generated_view_pin",
					TargetID:        pid,
					ExpectedVersion: *expectedVersion,
					CurrentVersion:  rec.Version,
					Current:         rec,
				}
			}
		}

		if err := bPins.Delete(key); err != nil {
			return err
		}
		if err := s.maybePinTxFault("unpin", "after_delete_entry"); err != nil {
			return err
		}

		if bByDef != nil {
			if rec.DefinitionID != "" {
				if cur := bByDef.Get(pinDefIndexKey(ws, rec.DefinitionID)); string(cur) == pid {
					if err := bByDef.Delete(pinDefIndexKey(ws, rec.DefinitionID)); err != nil {
						return err
					}
				}
			} else {
				// Corrupted entry fallback: remove any def index in this workspace pointing to pid.
				defPrefix := []byte("gvpindef|" + strconv.Itoa(len(ws)) + ":" + ws + "|")
				var delKeys [][]byte
				c := bByDef.Cursor()
				for k, v := c.Seek(defPrefix); k != nil && strings.HasPrefix(string(k), string(defPrefix)); k, v = c.Next() {
					if string(v) == pid {
						delKeys = append(delKeys, append([]byte(nil), k...))
					}
				}
				for _, dk := range delKeys {
					if err := bByDef.Delete(dk); err != nil {
						return err
					}
				}
			}
		}

		if bOrder != nil {
			ord, err := loadWorkspacePinOrderTx(bOrder, ws)
			if err == nil && len(ord) > 0 {
				filtered := make([]string, 0, len(ord))
				for _, id := range ord {
					if id != pid {
						filtered = append(filtered, id)
					}
				}
				if err := putJSON(bOrder, []byte(ws), filtered); err != nil {
					return err
				}
			}
		}
		if err := s.maybePinTxFault("unpin", "after_update_order"); err != nil {
			return err
		}

		removed = rec
		existed = true
		return nil
	})
	return removed, existed, err
}

// CleanupOrphanGeneratedViewRevisions removes ONLY unreferenced orphan
// presentation revisions and snapshots while strictly protecting:
//   - immutable historical message bindings (OriginalPresentationRev, OriginalSnapshotID)
//   - mutable active pointers (ActivePresentationRev, ActiveSnapshotID)
//   - all persisted pinned entries across all workspaces (PresentationRev, SnapshotID)
//   - all frozen GV-04 dialogue references (PresentationRev, SnapshotID)
//   - all pending presentation revision proposals (BasePresentationRev, BaseSnapshotID)
//   - all background view receipts (SnapshotID)
//   - all snapshots backed by persisted reflex execution evidence (SourceExecutionID)
func (s *Store) CleanupOrphanGeneratedViewRevisions(workspaceID string) (model.OrphanViewCleanupReport, error) {
	if s == nil || s.db == nil {
		return model.OrphanViewCleanupReport{}, errors.New("storage: store is closed")
	}
	filterWS := strings.TrimSpace(workspaceID)
	report := model.OrphanViewCleanupReport{WorkspaceID: filterWS}

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		if bDefs == nil && bSnaps == nil {
			return nil
		}

		protectedRevs := make(map[string]bool)
		protectedSnaps := make(map[string]bool)
		protectedDefs := make(map[string]bool)
		protectedExecIDs := make(map[string]bool)

		markRev := func(defID string, rev int64) {
			if defID != "" && rev >= 1 {
				protectedDefs[defID] = true
				protectedRevs[string(defRevKey(defID, rev))] = true
			}
		}
		markSnap := func(snapID string) {
			if id := strings.TrimSpace(snapID); id != "" {
				protectedSnaps[id] = true
			}
		}

		// 1. Historical message bindings (immutable archive).
		if b := tx.Bucket(bucketGeneratedViewBindings); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var rec model.GeneratedViewMessageBinding
				if json.Unmarshal(v, &rec) == nil {
					markRev(rec.DefinitionID, rec.OriginalPresentationRev)
					markSnap(rec.OriginalSnapshotID)
				}
				return nil
			})
		}

		// 2. Active pointers.
		if b := tx.Bucket(bucketGeneratedViewPointers); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var ptr model.GeneratedViewActivePointer
				if json.Unmarshal(v, &ptr) == nil {
					markRev(ptr.DefinitionID, ptr.ActivePresentationRev)
					markSnap(ptr.ActiveSnapshotID)
				}
				return nil
			})
		}

		// 3. All pinned entries across ALL workspaces.
		if b := tx.Bucket(bucketGeneratedViewPins); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var pin model.PinnedGeneratedViewEntry
				if json.Unmarshal(v, &pin) == nil {
					markRev(pin.DefinitionID, pin.PresentationRev)
					markSnap(pin.SnapshotID)
				}
				return nil
			})
		}

		// 4. Frozen GV-04 dialogue references.
		if b := tx.Bucket(bucketGeneratedViewRefs); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var ref model.FrozenGeneratedViewRef
				if json.Unmarshal(v, &ref) == nil {
					markRev(ref.DefinitionID, ref.PresentationRev)
					markSnap(ref.SnapshotID)
				}
				return nil
			})
		}

		// 5. Pending presentation revision proposals.
		if b := tx.Bucket(bucketGeneratedViewProposals); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var prop model.GeneratedViewRevisionProposal
				if json.Unmarshal(v, &prop) == nil && prop.Status == model.ProposalStatusPending {
					markRev(prop.DefinitionID, prop.BasePresentationRev)
					markSnap(prop.BaseSnapshotID)
				}
				return nil
			})
		}

		// 6. Background view receipts.
		if b := tx.Bucket(bucketGeneratedViewBgReceipts); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var rec model.BackgroundViewReceipt
				if json.Unmarshal(v, &rec) == nil {
					markSnap(rec.SnapshotID)
				}
				return nil
			})
		}

		// 7. Persisted reflex execution evidence.
		if b := tx.Bucket(bucketReflexRuns); b != nil {
			_ = b.ForEach(func(_, v []byte) error {
				var run model.TemporaryReflexRunRecord
				if json.Unmarshal(v, &run) == nil && strings.TrimSpace(run.Result.RunID) != "" {
					protectedExecIDs[strings.TrimSpace(run.Result.RunID)] = true
				}
				return nil
			})
		}

		// Also ensure any snapshot protected by execution evidence protects its
		// compatible presentation revision.
		if bSnaps != nil {
			_ = bSnaps.ForEach(func(_, v []byte) error {
				var snap model.GeneratedViewResultSnapshot
				if json.Unmarshal(v, &snap) == nil {
					if snap.SourceExecutionID != "" && protectedExecIDs[strings.TrimSpace(snap.SourceExecutionID)] {
						markSnap(snap.SnapshotID)
						markRev(snap.DefinitionID, snap.CompatiblePresentationRev)
					} else if protectedSnaps[snap.SnapshotID] {
						markRev(snap.DefinitionID, snap.CompatiblePresentationRev)
					}
				}
				return nil
			})
		}

		// Collect & delete orphan presentation revisions.
		if bDefs != nil {
			var delDefs [][]byte
			_ = bDefs.ForEach(func(k, v []byte) error {
				keyStr := string(k)
				var rev model.GeneratedViewDefinitionRevision
				if err := json.Unmarshal(v, &rev); err != nil {
					report.SkippedCount++
					return nil
				}
				if filterWS != "" && rev.SourceKey.WorkspaceID != filterWS {
					report.SkippedCount++
					return nil
				}
				if protectedRevs[keyStr] {
					report.SkippedCount++
					return nil
				}
				delDefs = append(delDefs, append([]byte(nil), k...))
				return nil
			})
			for _, k := range delDefs {
				if err := bDefs.Delete(k); err != nil {
					return err
				}
				report.DeletedRevisionKeys = append(report.DeletedRevisionKeys, string(k))
			}
		}

		// Collect & delete orphan snapshots.
		if bSnaps != nil {
			var delSnaps [][]byte
			_ = bSnaps.ForEach(func(k, v []byte) error {
				snapID := string(k)
				var snap model.GeneratedViewResultSnapshot
				if err := json.Unmarshal(v, &snap); err != nil {
					report.SkippedCount++
					return nil
				}
				if filterWS != "" && snap.SourceKey.WorkspaceID != filterWS {
					report.SkippedCount++
					return nil
				}
				if protectedSnaps[snapID] {
					report.SkippedCount++
					return nil
				}
				delSnaps = append(delSnaps, append([]byte(nil), k...))
				return nil
			})
			for _, k := range delSnaps {
				if err := bSnaps.Delete(k); err != nil {
					return err
				}
				report.DeletedSnapshotIDs = append(report.DeletedSnapshotIDs, string(k))
			}
		}

		for id := range protectedDefs {
			report.ProtectedDefinitionIDs = append(report.ProtectedDefinitionIDs, id)
		}
		for k := range protectedRevs {
			report.ProtectedRevisionKeys = append(report.ProtectedRevisionKeys, k)
		}
		for id := range protectedSnaps {
			report.ProtectedSnapshotIDs = append(report.ProtectedSnapshotIDs, id)
		}
		sort.Strings(report.ProtectedDefinitionIDs)
		sort.Strings(report.ProtectedRevisionKeys)
		sort.Strings(report.ProtectedSnapshotIDs)
		sort.Strings(report.DeletedRevisionKeys)
		sort.Strings(report.DeletedSnapshotIDs)
		return nil
	})
	return report, err
}

func loadWorkspacePinOrderTx(bOrder *bbolt.Bucket, workspaceID string) ([]string, error) {
	if bOrder == nil {
		return nil, nil
	}
	ord, ok, err := getJSON[[]string](bOrder, []byte(workspaceID))
	if err != nil || !ok {
		return nil, err
	}
	return ord, nil
}

func findPinWorkspaceTx(bPins *bbolt.Bucket, pinID string) (string, bool) {
	if bPins == nil || strings.TrimSpace(pinID) == "" {
		return "", false
	}
	var foundWS string
	var found bool
	_ = bPins.ForEach(func(k, _ []byte) error {
		if found {
			return nil
		}
		ws, id, ok := parsePinStorageKey(string(k))
		if ok && id == pinID {
			foundWS = ws
			found = true
		}
		return nil
	})
	return foundWS, found
}

func hasNonEmptyPinPreferences(p model.PinnedViewPreferences) bool {
	return p.SortColumn != "" || p.SortAsc || p.FilterColumn != "" ||
		p.FilterValue != "" || p.ActiveTab != 0 || len(p.CollapsedSections) > 0 || p.CompactMode
}

func pinPreferencesEqual(a, b model.PinnedViewPreferences) bool {
	return a.SortColumn == b.SortColumn &&
		a.SortAsc == b.SortAsc &&
		a.FilterColumn == b.FilterColumn &&
		a.FilterValue == b.FilterValue &&
		a.ActiveTab == b.ActiveTab &&
		a.CompactMode == b.CompactMode &&
		slices.Equal(a.CollapsedSections, b.CollapsedSections)
}
