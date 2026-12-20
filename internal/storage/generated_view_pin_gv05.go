package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

var (
	bucketGeneratedViewPins     = []byte("generated_view_pins")
	bucketGeneratedViewPinByDef = []byte("generated_view_pin_by_def")
	bucketGeneratedViewPinOrder = []byte("generated_view_pin_order")

	keySeqGeneratedViewPin = []byte("seq:gv_pin")

	// ErrPinCrossWorkspace is returned when a pin mutation or lookup targets a
	// pin_id that belongs to a different workspace (GV-05-2 fail-closed boundary).
	ErrPinCrossWorkspace = errors.New("storage: pinned generated view belongs to a different workspace")
)

var pinTxFaultHooks sync.Map // map[*Store]func(op, stage string) error

func (s *Store) setPinTxFaultHook(fn func(op, stage string) error) {
	if s == nil {
		return
	}
	if fn == nil {
		pinTxFaultHooks.Delete(s)
		return
	}
	pinTxFaultHooks.Store(s, fn)
}

func (s *Store) maybePinTxFault(op, stage string) error {
	if s == nil {
		return nil
	}
	if raw, ok := pinTxFaultHooks.Load(s); ok {
		if fn, okFn := raw.(func(string, string) error); okFn && fn != nil {
			return fn(op, stage)
		}
	}
	return nil
}

func pinWorkspacePrefix(workspaceID string) []byte {
	return []byte("gvpin|" + strconv.Itoa(len(workspaceID)) + ":" + workspaceID + "|")
}

func pinStorageKey(workspaceID, pinID string) []byte {
	return []byte(
		"gvpin|" + strconv.Itoa(len(workspaceID)) + ":" + workspaceID +
			"|" + strconv.Itoa(len(pinID)) + ":" + pinID,
	)
}

func parsePinStorageKey(raw string) (workspaceID, pinID string, ok bool) {
	const prefix = "gvpin|"
	if !strings.HasPrefix(raw, prefix) {
		return "", "", false
	}
	rest := raw[len(prefix):]
	wsLenStr, afterWSColon, hasColon := strings.Cut(rest, ":")
	if !hasColon {
		return "", "", false
	}
	wsLen, err := strconv.Atoi(wsLenStr)
	if err != nil || wsLen <= 0 || len(afterWSColon) < wsLen+1 || afterWSColon[wsLen] != '|' {
		return "", "", false
	}
	ws := afterWSColon[:wsLen]
	rem := afterWSColon[wsLen+1:]
	idLenStr, afterIDColon, hasIDColon := strings.Cut(rem, ":")
	if !hasIDColon {
		return "", "", false
	}
	idLen, err := strconv.Atoi(idLenStr)
	if err != nil || idLen <= 0 || len(afterIDColon) != idLen {
		return "", "", false
	}
	return ws, afterIDColon, true
}

func pinDefIndexKey(workspaceID, defID string) []byte {
	return []byte(
		"gvpindef|" + strconv.Itoa(len(workspaceID)) + ":" + workspaceID +
			"|" + strconv.Itoa(len(defID)) + ":" + defID,
	)
}

// PinGeneratedViewStorageRequest contains validated parameters for atomically
// persisting or idempotently updating a workspace-scoped PinnedGeneratedViewEntry.
type PinGeneratedViewStorageRequest struct {
	WorkspaceID     string
	DefinitionID    string
	PresentationRev int64
	SnapshotID      string
	Label           string
	Preferences     model.PinnedViewPreferences
	RuleRefs        []model.PinnedViewRuleNavRef
	PinnedBy        string
	ExpectedVersion *int64
}

// CorruptedPinRecord reports a single unreadable pin entry discovered during
// local workspace listing so startup remains resilient and allows removal.
type CorruptedPinRecord struct {
	WorkspaceID string
	PinID       string
	RawKey      string
	Err         string
}

// PinGeneratedView atomically persists a workspace-scoped pinned GeneratedView
// entry and updates its definition-dedupe and ordering indexes in a single bbolt
// transaction (GV-05 step 2, GV-05-1, GV-05-2).
//
// Pinning the same (WorkspaceID, DefinitionID) again is strictly idempotent and
// preserves a single unique entry. Any mid-transaction error rolls back every
// write with zero half-records.
func (s *Store) PinGeneratedView(req PinGeneratedViewStorageRequest) (model.PinnedGeneratedViewEntry, bool, error) {
	if s == nil || s.db == nil {
		return model.PinnedGeneratedViewEntry{}, false, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	defID := strings.TrimSpace(req.DefinitionID)
	if ws == "" || defID == "" {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: workspace_id and definition_id are required", ErrInvalidGeneratedView)
	}
	prefs, err := model.SanitizePinnedViewPreferences(req.Preferences)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: preferences: %v", ErrInvalidGeneratedView, err)
	}
	cleanRules := make([]model.PinnedViewRuleNavRef, 0, len(req.RuleRefs))
	seenRule := make(map[string]bool, len(req.RuleRefs))
	for _, rr := range req.RuleRefs {
		rr.GrantsAuthority = false
		if err := rr.Validate(); err != nil {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: rule_ref: %v", ErrInvalidGeneratedView, err)
		}
		if !seenRule[rr.RuleID] {
			seenRule[rr.RuleID] = true
			cleanRules = append(cleanRules, rr)
		}
	}

	var (
		out     model.PinnedGeneratedViewEntry
		created bool
	)
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		if bDefs == nil || bSnaps == nil || bPointers == nil {
			return ErrNotFound
		}

		ptr, okPtr, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(defID))
		if err != nil {
			return err
		}
		if !okPtr {
			return ErrNotFound
		}
		if ptr.SourceKey.WorkspaceID != ws {
			return fmt.Errorf("%w: definition %q belongs to workspace %q, not %q", ErrPinCrossWorkspace, defID, ptr.SourceKey.WorkspaceID, ws)
		}

		targetRev := req.PresentationRev
		if targetRev <= 0 {
			targetRev = ptr.ActivePresentationRev
		}
		defRev, okDef, err := getJSON[model.GeneratedViewDefinitionRevision](bDefs, defRevKey(defID, targetRev))
		if err != nil {
			return err
		}
		if !okDef {
			return fmt.Errorf("%w: definition %q rev %d missing", ErrNotFound, defID, targetRev)
		}
		if defRev.SourceKey.WorkspaceID != ws {
			return fmt.Errorf("%w: definition rev workspace mismatch", ErrPinCrossWorkspace)
		}

		targetSnapID := strings.TrimSpace(req.SnapshotID)
		if targetSnapID == "" {
			targetSnapID = ptr.ActiveSnapshotID
		}
		snap, okSnap, err := getJSON[model.GeneratedViewResultSnapshot](bSnaps, []byte(targetSnapID))
		if err != nil {
			return err
		}
		if !okSnap {
			return fmt.Errorf("%w: snapshot %q missing", ErrNotFound, targetSnapID)
		}
		if snap.DefinitionID != defID || snap.SourceKey.WorkspaceID != ws {
			return fmt.Errorf("%w: snapshot %q does not belong to (%s, %s)", ErrPinCrossWorkspace, targetSnapID, ws, defID)
		}

		label := strings.TrimSpace(req.Label)
		if label == "" {
			label = strings.TrimSpace(defRev.Layout.Title)
		}
		if label == "" {
			label = defID
		}
		cleanLabel, err := model.ValidatePinLabel(label)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}

		var queryRef *model.PinnedViewQueryRef
		capability := model.PinnedViewSnapshotOnly
		if snap.IsRefreshable() && snap.Binding != nil {
			capability = model.PinnedViewRefreshable
			q := model.PinnedViewQueryRef{
				ActionName:        snap.Binding.ActionName,
				SourceExecutionID: snap.Binding.SourceExecutionID,
				ResultStepID:      snap.Binding.ResultStepID,
				AllowedFields:     slices.Clone(snap.Binding.AllowedFields),
				Refreshable:       true,
				GrantsAuthority:   false,
			}
			if err := q.Validate(); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
			}
			queryRef = &q
		}

		bPins, err := tx.CreateBucketIfNotExists(bucketGeneratedViewPins)
		if err != nil {
			return err
		}
		bByDef, err := tx.CreateBucketIfNotExists(bucketGeneratedViewPinByDef)
		if err != nil {
			return err
		}
		bOrder, err := tx.CreateBucketIfNotExists(bucketGeneratedViewPinOrder)
		if err != nil {
			return err
		}

		now := s.now()
		defIdxKey := pinDefIndexKey(ws, defID)
		if existingPinIDBytes := bByDef.Get(defIdxKey); len(existingPinIDBytes) > 0 {
			existingPinID := string(existingPinIDBytes)
			existing, okExisting, err := getJSON[model.PinnedGeneratedViewEntry](bPins, pinStorageKey(ws, existingPinID))
			if err != nil {
				return err
			}
			if okExisting {
				if req.ExpectedVersion != nil && existing.Version != *req.ExpectedVersion {
					return &VersionConflictError{
						Object:          "generated_view_pin",
						TargetID:        existing.PinID,
						ExpectedVersion: *req.ExpectedVersion,
						CurrentVersion:  existing.Version,
						Current:         existing,
					}
				}
				nextLabel := existing.Label
				if strings.TrimSpace(req.Label) != "" {
					nextLabel = cleanLabel
				}
				nextRules := existing.RuleRefs
				if len(cleanRules) > 0 {
					nextRules = cleanRules
				}
				nextPrefs := existing.Preferences
				if hasNonEmptyPinPreferences(prefs) {
					nextPrefs = prefs
				}
				changed := existing.PresentationRev != targetRev ||
					existing.SnapshotID != targetSnapID ||
					existing.Label != nextLabel ||
					existing.Capability != capability ||
					existing.TrustLevel != snap.TrustLevel ||
					!slices.Equal(existing.RuleRefs, nextRules) ||
					!pinPreferencesEqual(existing.Preferences, nextPrefs)
				if !changed {
					out = existing.Clone()
					created = false
					return nil
				}
				existing.PresentationRev = targetRev
				existing.SnapshotID = targetSnapID
				existing.Label = nextLabel
				existing.TrustLevel = snap.TrustLevel
				existing.Capability = capability
				existing.ObservedAt = snap.ObservedAt
				existing.RedactedSummary = defRev.RedactedSummary
				existing.QueryRef = queryRef
				existing.RuleRefs = nextRules
				existing.Preferences = nextPrefs
				existing.Dormant = true
				existing.Version++
				existing.UpdatedAt = now
				if err := existing.Validate(); err != nil {
					return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
				}
				if err := putJSON(bPins, pinStorageKey(ws, existing.PinID), existing); err != nil {
					return err
				}
				if err := s.maybePinTxFault("pin", "after_update_entry"); err != nil {
					return err
				}
				out = existing.Clone()
				created = false
				return nil
			}
		}

		pinSeq, err := nextCounter(tx, keySeqGeneratedViewPin)
		if err != nil {
			return err
		}
		pinID := fmt.Sprintf("gvpin-%d", pinSeq)

		orderList, err := loadWorkspacePinOrderTx(bOrder, ws)
		if err != nil {
			return err
		}
		orderList = append(orderList, pinID)

		entry := model.PinnedGeneratedViewEntry{
			PinID:           pinID,
			WorkspaceID:     ws,
			DefinitionID:    defID,
			PresentationRev: targetRev,
			SnapshotID:      targetSnapID,
			SourceKey:       defRev.SourceKey,
			Label:           cleanLabel,
			Order:           len(orderList) - 1,
			Version:         1,
			TrustLevel:      snap.TrustLevel,
			Capability:      capability,
			ObservedAt:      snap.ObservedAt,
			RedactedSummary: defRev.RedactedSummary,
			QueryRef:        queryRef,
			RuleRefs:        cleanRules,
			Preferences:     prefs,
			Dormant:         true,
			PinnedBy:        strings.TrimSpace(req.PinnedBy),
			PinnedAt:        now,
			UpdatedAt:       now,
		}
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}

		if err := putJSON(bPins, pinStorageKey(ws, pinID), entry); err != nil {
			return err
		}
		if err := s.maybePinTxFault("pin", "after_put_entry"); err != nil {
			return err
		}
		if err := bByDef.Put(defIdxKey, []byte(pinID)); err != nil {
			return fmt.Errorf("storage: put pin def index: %w", err)
		}
		if err := s.maybePinTxFault("pin", "after_put_def_index"); err != nil {
			return err
		}
		if err := putJSON(bOrder, []byte(ws), orderList); err != nil {
			return err
		}
		if err := s.maybePinTxFault("pin", "after_put_order"); err != nil {
			return err
		}

		out = entry.Clone()
		created = true
		return nil
	})
	return out, created, err
}

// GetPinnedGeneratedView fetches a pinned entry strictly within workspaceID.
func (s *Store) GetPinnedGeneratedView(workspaceID, pinID string) (model.PinnedGeneratedViewEntry, bool, error) {
	if s == nil || s.db == nil {
		return model.PinnedGeneratedViewEntry{}, false, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	if ws == "" || pid == "" {
		return model.PinnedGeneratedViewEntry{}, false, nil
	}
	var out model.PinnedGeneratedViewEntry
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewPins)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.PinnedGeneratedViewEntry](b, pinStorageKey(ws, pid))
		if err != nil {
			return err
		}
		if ok {
			out = rec.Clone()
			found = true
		}
		return nil
	})
	return out, found, err
}

// FindPinnedGeneratedViewWorkspace checks whether pinID exists in any workspace
// and returns its owning workspaceID so callers can distinguish cross-workspace
// access attempts from not-found.
func (s *Store) FindPinnedGeneratedViewWorkspace(pinID string) (string, bool, error) {
	if s == nil || s.db == nil {
		return "", false, errors.New("storage: store is closed")
	}
	pid := strings.TrimSpace(pinID)
	if pid == "" {
		return "", false, nil
	}
	var foundWS string
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewPins)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, _ []byte) error {
			if found {
				return nil
			}
			ws, id, ok := parsePinStorageKey(string(k))
			if ok && id == pid {
				foundWS = ws
				found = true
			}
			return nil
		})
	})
	return foundWS, found, err
}

// ListPinnedGeneratedViews returns all valid pins in workspaceID ordered by
// their persisted Order plus any corrupted pin entries isolated cleanly so a
// single damaged record never breaks startup or blocks removing invalid items.
func (s *Store) ListPinnedGeneratedViews(workspaceID string) ([]model.PinnedGeneratedViewEntry, []CorruptedPinRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		return []model.PinnedGeneratedViewEntry{}, nil, nil
	}

	entries := make([]model.PinnedGeneratedViewEntry, 0)
	var corrupted []CorruptedPinRecord
	var orderIdx map[string]int

	err := s.db.View(func(tx *bbolt.Tx) error {
		bPins := tx.Bucket(bucketGeneratedViewPins)
		if bPins == nil {
			return nil
		}
		if bOrder := tx.Bucket(bucketGeneratedViewPinOrder); bOrder != nil {
			if ord, err := loadWorkspacePinOrderTx(bOrder, ws); err == nil && len(ord) > 0 {
				orderIdx = make(map[string]int, len(ord))
				for i, id := range ord {
					orderIdx[id] = i
				}
			}
		}

		prefix := pinWorkspacePrefix(ws)
		c := bPins.Cursor()
		for k, v := c.Seek(prefix); k != nil && strings.HasPrefix(string(k), string(prefix)); k, v = c.Next() {
			rawKey := string(k)
			keyWS, keyPinID, parsed := parsePinStorageKey(rawKey)
			if !parsed || keyWS != ws {
				continue
			}
			var rec model.PinnedGeneratedViewEntry
			if err := json.Unmarshal(v, &rec); err != nil {
				corrupted = append(corrupted, CorruptedPinRecord{
					WorkspaceID: ws,
					PinID:       keyPinID,
					RawKey:      rawKey,
					Err:         fmt.Sprintf("corrupted pin json: %v", err),
				})
				continue
			}
			if rec.WorkspaceID != ws || rec.PinID != keyPinID {
				corrupted = append(corrupted, CorruptedPinRecord{
					WorkspaceID: ws,
					PinID:       keyPinID,
					RawKey:      rawKey,
					Err:         "pin key mismatch with stored workspace_id/pin_id",
				})
				continue
			}
			if idx, ok := orderIdx[rec.PinID]; ok {
				rec.Order = idx
			}
			entries = append(entries, rec.Clone())
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Order != entries[j].Order {
			return entries[i].Order < entries[j].Order
		}
		return comparePrefixedID(entries[i].PinID, entries[j].PinID, "gvpin-") < 0
	})
	sort.Slice(corrupted, func(i, j int) bool {
		return comparePrefixedID(corrupted[i].PinID, corrupted[j].PinID, "gvpin-") < 0
	})
	return entries, corrupted, nil
}

// RenamePinnedGeneratedView atomically updates a pinned entry's display label
// after verifying workspace ownership and optimistic ExpectedVersion (GV-05 step 2).
func (s *Store) RenamePinnedGeneratedView(workspaceID, pinID, newLabel string, expectedVersion int64) (model.PinnedGeneratedViewEntry, error) {
	if s == nil || s.db == nil {
		return model.PinnedGeneratedViewEntry{}, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	if ws == "" || pid == "" {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: workspace_id and pin_id are required", ErrInvalidGeneratedView)
	}
	if expectedVersion < 1 {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: expected_version must be >= 1", ErrInvalidGeneratedView)
	}
	cleanLabel, err := model.ValidatePinLabel(newLabel)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
	}

	var out model.PinnedGeneratedViewEntry
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bPins := tx.Bucket(bucketGeneratedViewPins)
		if bPins == nil {
			return ErrNotFound
		}
		key := pinStorageKey(ws, pid)
		rec, ok, err := getJSON[model.PinnedGeneratedViewEntry](bPins, key)
		if err != nil {
			return err
		}
		if !ok {
			if otherWS, exists := findPinWorkspaceTx(bPins, pid); exists && otherWS != ws {
				return fmt.Errorf("%w: pin %q belongs to workspace %q, not %q", ErrPinCrossWorkspace, pid, otherWS, ws)
			}
			return ErrNotFound
		}
		if rec.Version != expectedVersion {
			return &VersionConflictError{
				Object:          "generated_view_pin",
				TargetID:        pid,
				ExpectedVersion: expectedVersion,
				CurrentVersion:  rec.Version,
				Current:         rec,
			}
		}
		rec.Label = cleanLabel
		rec.Version++
		rec.UpdatedAt = s.now()
		if err := rec.Validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}
		if err := putJSON(bPins, key, rec); err != nil {
			return err
		}
		if err := s.maybePinTxFault("rename", "after_put_entry"); err != nil {
			return err
		}
		out = rec.Clone()
		return nil
	})
	return out, err
}

// ReorderPinnedGeneratedViews atomically updates workspace pin ordering after
// verifying every pin_id belongs to workspaceID and matches ExpectedVersions.
func (s *Store) ReorderPinnedGeneratedViews(workspaceID string, orderedPinIDs []string, expectedVersions map[string]int64) ([]model.PinnedGeneratedViewEntry, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrInvalidGeneratedView)
	}
	seen := make(map[string]bool, len(orderedPinIDs))
	cleanOrder := make([]string, 0, len(orderedPinIDs))
	for _, raw := range orderedPinIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("%w: empty pin_id in ordered_pin_ids", ErrInvalidGeneratedView)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: duplicate pin_id %q in ordered_pin_ids", ErrInvalidGeneratedView, id)
		}
		seen[id] = true
		cleanOrder = append(cleanOrder, id)
	}

	var out []model.PinnedGeneratedViewEntry
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bPins := tx.Bucket(bucketGeneratedViewPins)
		bOrder, err := tx.CreateBucketIfNotExists(bucketGeneratedViewPinOrder)
		if err != nil {
			return err
		}
		if bPins == nil {
			if len(cleanOrder) == 0 {
				return nil
			}
			return ErrNotFound
		}

		// Collect all valid pins currently in this workspace.
		wsPins := make(map[string]model.PinnedGeneratedViewEntry)
		prefix := pinWorkspacePrefix(ws)
		c := bPins.Cursor()
		for k, v := c.Seek(prefix); k != nil && strings.HasPrefix(string(k), string(prefix)); k, v = c.Next() {
			keyWS, keyPinID, parsed := parsePinStorageKey(string(k))
			if !parsed || keyWS != ws {
				continue
			}
			var rec model.PinnedGeneratedViewEntry
			if err := json.Unmarshal(v, &rec); err != nil {
				continue
			}
			wsPins[keyPinID] = rec
		}

		for _, pid := range cleanOrder {
			if _, ok := wsPins[pid]; !ok {
				if otherWS, exists := findPinWorkspaceTx(bPins, pid); exists && otherWS != ws {
					return fmt.Errorf("%w: pin %q belongs to workspace %q, not %q", ErrPinCrossWorkspace, pid, otherWS, ws)
				}
				return fmt.Errorf("%w: pin %q not found in workspace %q", ErrNotFound, pid, ws)
			}
		}

		// Append any remaining workspace pins not explicitly listed in cleanOrder
		// at the tail in deterministic order so no entry is silently dropped.
		remaining := make([]model.PinnedGeneratedViewEntry, 0)
		for pid, rec := range wsPins {
			if !seen[pid] {
				remaining = append(remaining, rec)
			}
		}
		sort.Slice(remaining, func(i, j int) bool {
			if remaining[i].Order != remaining[j].Order {
				return remaining[i].Order < remaining[j].Order
			}
			return comparePrefixedID(remaining[i].PinID, remaining[j].PinID, "gvpin-") < 0
		})
		for _, rec := range remaining {
			cleanOrder = append(cleanOrder, rec.PinID)
		}

		// Verify optional expected versions before mutating anything.
		for pid, expVer := range expectedVersions {
			rec, ok := wsPins[pid]
			if !ok {
				if otherWS, exists := findPinWorkspaceTx(bPins, pid); exists && otherWS != ws {
					return fmt.Errorf("%w: pin %q belongs to workspace %q, not %q", ErrPinCrossWorkspace, pid, otherWS, ws)
				}
				return fmt.Errorf("%w: pin %q not found", ErrNotFound, pid)
			}
			if rec.Version != expVer {
				return &VersionConflictError{
					Object:          "generated_view_pin",
					TargetID:        pid,
					ExpectedVersion: expVer,
					CurrentVersion:  rec.Version,
					Current:         rec,
				}
			}
		}

		now := s.now()
		out = make([]model.PinnedGeneratedViewEntry, 0, len(cleanOrder))
		for idx, pid := range cleanOrder {
			rec := wsPins[pid]
			if rec.Order != idx {
				rec.Order = idx
				rec.Version++
				rec.UpdatedAt = now
				if err := putJSON(bPins, pinStorageKey(ws, pid), rec); err != nil {
					return err
				}
			}
			out = append(out, rec.Clone())
		}
		if err := s.maybePinTxFault("reorder", "after_update_entries"); err != nil {
			return err
		}
		if err := putJSON(bOrder, []byte(ws), cleanOrder); err != nil {
			return err
		}
		if err := s.maybePinTxFault("reorder", "after_put_order"); err != nil {
			return err
		}
		return nil
	})
	return out, err
}
