package storage

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

var (
	// ErrUnsupportedViewSchema is returned when a generated view payload uses
	// an unknown or unsupported schema version (GV-01-2).
	ErrUnsupportedViewSchema = errors.New("storage: unsupported generated view schema version")

	// ErrUnverifiedExecutionClaim is returned when a caller attempts to persist
	// a host_verified snapshot without passing binding verification (GV-01-2).
	ErrUnverifiedExecutionClaim = errors.New("storage: unverified execution claim cannot be marked host_verified")

	// ErrStreamMigrationConflict is returned when a streaming provisional key is
	// migrated more than once to conflicting finalized source keys (D167, GV-01).
	ErrStreamMigrationConflict = errors.New("storage: stream key already migrated to a different source key")

	// ErrInvalidGeneratedView is returned when generated view metadata fails validation.
	ErrInvalidGeneratedView = errors.New("storage: invalid generated view payload")
)

// CreateGeneratedViewRequest creates a new host-owned GeneratedView definition
// (revision 1), its initial immutable factual snapshot, its immutable historical
// message binding, and its mutable active pointer (v1).
type CreateGeneratedViewRequest struct {
	SourceKey       model.GeneratedViewSourceKey
	StreamKey       *model.GeneratedViewStreamKey
	Provenance      model.GeneratedViewProvenance
	RawSource       string
	Layout          model.NormalizedViewLayout
	ChangeSummary   string
	CreatedBy       string
	Bindings        []model.ViewBindingRequest
	BindingVerifier model.ViewBindingVerifier
	StaticMetrics   map[string]model.ProjectedValue
}

// CreateGeneratedViewResult returns every durable record created atomically for
// a newly finalized DeepUI block.
type CreateGeneratedViewResult struct {
	Definition    model.GeneratedViewDefinitionRevision
	Snapshot      model.GeneratedViewResultSnapshot
	Binding       model.GeneratedViewMessageBinding
	ActivePointer model.GeneratedViewActivePointer
	BindingResult model.ViewBindingResult
}

// AppendPresentationRevisionRequest appends an immutable presentation revision
// under an existing DefinitionID without modifying any factual snapshot or
// historical message binding (D167, GV-01-1, GV-04).
type AppendPresentationRevisionRequest struct {
	DefinitionID           string
	ExpectedPointerVersion *int64
	ExpectedActiveRev      *int64
	RawSource              string
	Layout                 model.NormalizedViewLayout
	ChangeSummary          string
	CreatedBy              string
	// Activate controls whether ActivePointer.ActivePresentationRev moves to
	// the new revision. Nil defaults to true.
	Activate *bool
}

// AppendResultSnapshotRequest appends a new immutable factual ResultSnapshot
// under an existing DefinitionID without modifying historical message bindings
// or prior snapshots (D167, GV-01-1, GV-06).
type AppendResultSnapshotRequest struct {
	DefinitionID              string
	CompatiblePresentationRev int64
	ExpectedPointerVersion    *int64
	Bindings                  []model.ViewBindingRequest
	BindingVerifier           model.ViewBindingVerifier
	RequireVerified           bool
	StaticMetrics             map[string]model.ProjectedValue
	// Activate controls whether ActivePointer.ActiveSnapshotID moves to the new
	// snapshot. Nil defaults to true.
	Activate *bool
}

func defRevKey(defID string, rev int64) []byte {
	return []byte(fmt.Sprintf("%s:%020d", defID, rev))
}

func defRevPrefix(defID string) []byte {
	return []byte(defID + ":")
}

func stableControlIDs(controls []model.ControlDescriptor) []string {
	if len(controls) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(controls))
	out := make([]string, 0, len(controls))
	for _, c := range controls {
		if c.Stable && c.ControlID != "" && !seen[c.ControlID] {
			seen[c.ControlID] = true
			out = append(out, c.ControlID)
		}
	}
	slices.Sort(out)
	return out
}

func cloneProjectedValueMap(in map[string]model.ProjectedValue) map[string]model.ProjectedValue {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]model.ProjectedValue, len(in))
	for k, v := range in {
		out[k] = v.Clone()
	}
	return out
}

func checkBindingCoordsAgainstSource(reqs []model.ViewBindingRequest, src model.GeneratedViewSourceKey, requireSegmentAndBlock bool) string {
	for _, r := range reqs {
		if r.WorkspaceID != src.WorkspaceID {
			return "binding_workspace_source_mismatch"
		}
		if requireSegmentAndBlock {
			if r.SegmentID != src.SegmentID {
				return "binding_segment_source_mismatch"
			}
			if r.BlockID != src.BlockID {
				return "binding_block_source_mismatch"
			}
		}
	}
	return ""
}

// CreateGeneratedView atomically mints host-assigned DefinitionID and SnapshotID,
// verifies any optional read-only execution binding fail-closed, stores revision 1
// and snapshot 1, anchors the immutable historical message binding, and initializes
// the mutable active pointer.
func (s *Store) CreateGeneratedView(req CreateGeneratedViewRequest) (CreateGeneratedViewResult, error) {
	if s == nil || s.db == nil {
		return CreateGeneratedViewResult{}, errors.New("storage: store is closed")
	}
	if err := req.SourceKey.Validate(); err != nil {
		return CreateGeneratedViewResult{}, fmt.Errorf("%w: source_key: %v", ErrInvalidGeneratedView, err)
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(req.Layout.SchemaVersion) {
		return CreateGeneratedViewResult{}, fmt.Errorf("%w: %d", ErrUnsupportedViewSchema, req.Layout.SchemaVersion)
	}
	if err := req.Layout.Validate(); err != nil {
		return CreateGeneratedViewResult{}, fmt.Errorf("%w: layout: %v", ErrInvalidGeneratedView, err)
	}
	if req.StreamKey != nil {
		if err := req.StreamKey.Validate(); err != nil {
			return CreateGeneratedViewResult{}, fmt.Errorf("%w: stream_key: %v", ErrInvalidGeneratedView, err)
		}
		if req.StreamKey.WorkspaceID != req.SourceKey.WorkspaceID || req.StreamKey.SegmentID != req.SourceKey.SegmentID {
			return CreateGeneratedViewResult{}, fmt.Errorf("%w: stream_key workspace/segment mismatch", ErrInvalidGeneratedView)
		}
	}

	now := s.now()
	verifier := req.BindingVerifier
	if verifier == nil && len(req.Bindings) > 0 {
		verifier = s.NewReflexRunBindingVerifier()
	}
	var bindRes model.ViewBindingResult
	if mismatchReason := checkBindingCoordsAgainstSource(req.Bindings, req.SourceKey, true); mismatchReason != "" {
		bindRes = model.ViewBindingResult{
			Verified:      false,
			TrustLevel:    model.ViewTrustModelStatic,
			Status:        model.SnapshotStatusDegraded,
			DegradeReason: mismatchReason,
			Coverage:      model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: req.SourceKey.WorkspaceID},
			ObservedAt:    now,
		}
	} else {
		bindRes = model.ResolveBlockBindings(req.Bindings, verifier, now)
	}

	// Host strictly owns trust assignment: untrusted provenance is sanitized first.
	prov := model.SanitizeUntrustedProvenance(req.SourceKey, req.Provenance, now)
	if req.StreamKey != nil {
		sk := *req.StreamKey
		prov.StreamKey = &sk
	}
	prov.TrustLevel = bindRes.TrustLevel
	prov.DegradeReason = bindRes.DegradeReason
	if req.Layout.Degraded {
		prov.TrustLevel = model.ViewTrustDegraded
		if prov.DegradeReason == "" && len(req.Layout.DegradeReasons) > 0 {
			prov.DegradeReason = strings.Join(req.Layout.DegradeReasons, "; ")
		}
	}

	snapTrust := bindRes.TrustLevel
	snapStatus := bindRes.Status
	snapDegrade := bindRes.DegradeReason
	if req.Layout.Degraded {
		snapTrust = model.ViewTrustDegraded
		snapStatus = model.SnapshotStatusDegraded
		if snapDegrade == "" && len(req.Layout.DegradeReasons) > 0 {
			snapDegrade = strings.Join(req.Layout.DegradeReasons, "; ")
		}
	}

	var out CreateGeneratedViewResult
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		bBindings := tx.Bucket(bucketGeneratedViewBindings)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		bStreams := tx.Bucket(bucketGeneratedViewStreamMap)
		if bDefs == nil || bSnaps == nil || bBindings == nil || bPointers == nil || bStreams == nil {
			return errors.New("storage: generated view buckets missing")
		}

		srcKeyBytes := []byte(req.SourceKey.CanonicalKey())
		if existing := bBindings.Get(srcKeyBytes); existing != nil {
			return fmt.Errorf("%w: generated view already exists for %s", ErrAlreadyExists, req.SourceKey.CanonicalKey())
		}

		if req.StreamKey != nil {
			skBytes := []byte(req.StreamKey.CanonicalKey())
			if existingMig, ok, err := getJSON[model.GeneratedViewStreamMigration](bStreams, skBytes); err != nil {
				return err
			} else if ok && (!existingMig.FinalSourceKey.Equal(req.SourceKey) || existingMig.DefinitionID != "") {
				return fmt.Errorf("%w: stream %s -> %s", ErrStreamMigrationConflict, req.StreamKey.CanonicalKey(), existingMig.FinalSourceKey.CanonicalKey())
			}
		}

		defSeq, err := nextCounter(tx, keySeqGeneratedViewDef)
		if err != nil {
			return err
		}
		snapSeq, err := nextCounter(tx, keySeqGeneratedViewSnap)
		if err != nil {
			return err
		}
		defID := fmt.Sprintf("gvdef-%d", defSeq)
		snapID := fmt.Sprintf("gvsnap-%d", snapSeq)

		changeSummary := strings.TrimSpace(req.ChangeSummary)
		if changeSummary == "" {
			changeSummary = "initial"
		}
		defRev := model.GeneratedViewDefinitionRevision{
			DefinitionID:    defID,
			Revision:        1,
			SchemaVersion:   req.Layout.SchemaVersion,
			SourceKey:       req.SourceKey,
			Provenance:      prov,
			RawSource:       req.RawSource,
			Layout:          req.Layout,
			ControlIDs:      stableControlIDs(req.Layout.Controls),
			FieldMappings:   slices.Clone(req.Layout.FieldMappings),
			RedactedSummary: req.Layout.RedactedSummary,
			ChangeSummary:   changeSummary,
			CreatedBy:       strings.TrimSpace(req.CreatedBy),
			CreatedAt:       now,
		}
		if err := defRev.Validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}

		snap := model.GeneratedViewResultSnapshot{
			SnapshotID:                snapID,
			DefinitionID:              defID,
			CompatiblePresentationRev: 1,
			SourceKey:                 req.SourceKey,
			TrustLevel:                snapTrust,
			Status:                    snapStatus,
			ObservedAt:                bindRes.ObservedAt,
			Coverage:                  bindRes.Coverage,
			DegradeReason:             snapDegrade,
			CreatedAt:                 now,
		}
		if snap.Coverage.WorkspaceID == "" {
			snap.Coverage.WorkspaceID = req.SourceKey.WorkspaceID
		}
		if bindRes.Verified && !req.Layout.Degraded && bindRes.Binding != nil {
			snap.SourceExecutionID = bindRes.Binding.SourceExecutionID
			bCopy := *bindRes.Binding
			bCopy.AllowedFields = slices.Clone(bindRes.Binding.AllowedFields)
			snap.Binding = &bCopy
			snap.Objects = slices.Clone(bindRes.Objects)
			snap.ApprovedFields = slices.Clone(bindRes.ApprovedFields)
			snap.ProjectedRows = bindRes.ProjectedRows
			snap.SummaryMetrics = cloneProjectedValueMap(bindRes.SummaryMetrics)
		} else if len(req.StaticMetrics) > 0 {
			snap.SummaryMetrics = cloneProjectedValueMap(req.StaticMetrics)
		}
		if err := snap.Validate(); err != nil {
			return fmt.Errorf("%w: snapshot: %v", ErrInvalidGeneratedView, err)
		}

		msgBinding := model.GeneratedViewMessageBinding{
			SourceKey:               req.SourceKey,
			DefinitionID:            defID,
			OriginalPresentationRev: 1,
			OriginalSnapshotID:      snapID,
			CreatedAt:               now,
		}
		ptr := model.GeneratedViewActivePointer{
			DefinitionID:          defID,
			SourceKey:             req.SourceKey,
			ActivePresentationRev: 1,
			ActiveSnapshotID:      snapID,
			LatestPresentationRev: 1,
			PointerVersion:        1,
			UpdatedAt:             now,
		}

		if err := putJSON(bDefs, defRevKey(defID, 1), defRev); err != nil {
			return err
		}
		if err := putJSON(bSnaps, []byte(snapID), snap); err != nil {
			return err
		}
		if err := putJSON(bBindings, srcKeyBytes, msgBinding); err != nil {
			return err
		}
		if err := putJSON(bPointers, []byte(defID), ptr); err != nil {
			return err
		}
		if req.StreamKey != nil {
			mig := model.GeneratedViewStreamMigration{
				StreamKey:      *req.StreamKey,
				FinalSourceKey: req.SourceKey,
				DefinitionID:   defID,
				MigratedAt:     now,
			}
			if err := putJSON(bStreams, []byte(req.StreamKey.CanonicalKey()), mig); err != nil {
				return err
			}
		}

		out = CreateGeneratedViewResult{
			Definition:    defRev,
			Snapshot:      snap,
			Binding:       msgBinding,
			ActivePointer: ptr,
			BindingResult: bindRes,
		}
		return nil
	})
	return out, err
}

// MigrateGeneratedViewStreamKey performs a one-time atomic migration from a
// streaming provisional key to a finalized message source key (D167, GV-01/02).
// Repeated calls with the identical target return (existing, false, nil).
// Conflicting targets fail closed with ErrStreamMigrationConflict.
func (s *Store) MigrateGeneratedViewStreamKey(
	streamKey model.GeneratedViewStreamKey,
	finalKey model.GeneratedViewSourceKey,
	defID string,
) (model.GeneratedViewStreamMigration, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewStreamMigration{}, false, errors.New("storage: store is closed")
	}
	if err := streamKey.Validate(); err != nil {
		return model.GeneratedViewStreamMigration{}, false, fmt.Errorf("%w: stream_key: %v", ErrInvalidGeneratedView, err)
	}
	if err := finalKey.Validate(); err != nil {
		return model.GeneratedViewStreamMigration{}, false, fmt.Errorf("%w: final_source_key: %v", ErrInvalidGeneratedView, err)
	}
	if streamKey.WorkspaceID != finalKey.WorkspaceID || streamKey.SegmentID != finalKey.SegmentID {
		return model.GeneratedViewStreamMigration{}, false, fmt.Errorf("%w: stream_key workspace/segment mismatch", ErrInvalidGeneratedView)
	}
	defID = strings.TrimSpace(defID)

	var out model.GeneratedViewStreamMigration
	var migratedNow bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bStreams := tx.Bucket(bucketGeneratedViewStreamMap)
		if bStreams == nil {
			return errors.New("storage: generated_view_stream_map bucket missing")
		}
		key := []byte(streamKey.CanonicalKey())
		if existing, ok, err := getJSON[model.GeneratedViewStreamMigration](bStreams, key); err != nil {
			return err
		} else if ok {
			if !existing.FinalSourceKey.Equal(finalKey) || (defID != "" && existing.DefinitionID != "" && existing.DefinitionID != defID) {
				return fmt.Errorf("%w: %s already bound to %s", ErrStreamMigrationConflict, streamKey.CanonicalKey(), existing.FinalSourceKey.CanonicalKey())
			}
			out = existing
			migratedNow = false
			return nil
		}
		mig := model.GeneratedViewStreamMigration{
			StreamKey:      streamKey,
			FinalSourceKey: finalKey,
			DefinitionID:   defID,
			MigratedAt:     s.now(),
		}
		if err := putJSON(bStreams, key, mig); err != nil {
			return err
		}
		out = mig
		migratedNow = true
		return nil
	})
	return out, migratedNow, err
}

// GetGeneratedViewStreamMigration looks up an existing stream-to-final migration.
func (s *Store) GetGeneratedViewStreamMigration(streamKey model.GeneratedViewStreamKey) (model.GeneratedViewStreamMigration, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewStreamMigration{}, false, errors.New("storage: store is closed")
	}
	if err := streamKey.Validate(); err != nil {
		return model.GeneratedViewStreamMigration{}, false, err
	}
	var out model.GeneratedViewStreamMigration
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewStreamMap)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewStreamMigration](b, []byte(streamKey.CanonicalKey()))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// AppendPresentationRevision creates a new immutable presentation revision for
// an existing DefinitionID and optionally advances ActivePointer atomically.
// It NEVER modifies any factual ResultSnapshot or historical MessageBinding.
func (s *Store) AppendPresentationRevision(req AppendPresentationRevisionRequest) (model.GeneratedViewDefinitionRevision, model.GeneratedViewActivePointer, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, errors.New("storage: store is closed")
	}
	defID := strings.TrimSpace(req.DefinitionID)
	if defID == "" {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, fmt.Errorf("%w: definition_id is required", ErrInvalidGeneratedView)
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(req.Layout.SchemaVersion) {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %d", ErrUnsupportedViewSchema, req.Layout.SchemaVersion)
	}
	if err := req.Layout.Validate(); err != nil {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, fmt.Errorf("%w: layout: %v", ErrInvalidGeneratedView, err)
	}
	activate := req.Activate == nil || *req.Activate

	var outRev model.GeneratedViewDefinitionRevision
	var outPtr model.GeneratedViewActivePointer
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		if bDefs == nil || bPointers == nil {
			return errors.New("storage: generated view buckets missing")
		}
		ptr, ok, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(defID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if req.ExpectedPointerVersion != nil && ptr.PointerVersion != *req.ExpectedPointerVersion {
			return &VersionConflictError{
				Object:          "generated_view",
				TargetID:        defID,
				ExpectedVersion: *req.ExpectedPointerVersion,
				CurrentVersion:  ptr.PointerVersion,
				Current:         ptr,
			}
		}
		if req.ExpectedActiveRev != nil && ptr.ActivePresentationRev != *req.ExpectedActiveRev {
			return &VersionConflictError{
				Object:          "generated_view_presentation",
				TargetID:        defID,
				ExpectedVersion: *req.ExpectedActiveRev,
				CurrentVersion:  ptr.ActivePresentationRev,
				Current:         ptr,
			}
		}

		parentRev, ok, err := getJSON[model.GeneratedViewDefinitionRevision](bDefs, defRevKey(defID, ptr.ActivePresentationRev))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}

		now := s.now()
		newRevNo := ptr.LatestPresentationRev + 1
		prov := parentRev.Provenance
		if req.Layout.Degraded {
			prov.TrustLevel = model.ViewTrustDegraded
			if len(req.Layout.DegradeReasons) > 0 {
				prov.DegradeReason = strings.Join(req.Layout.DegradeReasons, "; ")
			}
		}

		newRev := model.GeneratedViewDefinitionRevision{
			DefinitionID:    defID,
			Revision:        newRevNo,
			SchemaVersion:   req.Layout.SchemaVersion,
			SourceKey:       ptr.SourceKey,
			Provenance:      prov,
			RawSource:       req.RawSource,
			Layout:          req.Layout,
			ControlIDs:      stableControlIDs(req.Layout.Controls),
			FieldMappings:   slices.Clone(req.Layout.FieldMappings),
			RedactedSummary: req.Layout.RedactedSummary,
			ParentRevision:  ptr.ActivePresentationRev,
			ChangeSummary:   strings.TrimSpace(req.ChangeSummary),
			CreatedBy:       strings.TrimSpace(req.CreatedBy),
			CreatedAt:       now,
		}
		if err := newRev.Validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}
		if err := putJSON(bDefs, defRevKey(defID, newRevNo), newRev); err != nil {
			return err
		}

		ptr.LatestPresentationRev = newRevNo
		if activate {
			ptr.ActivePresentationRev = newRevNo
		}
		ptr.PointerVersion++
		ptr.UpdatedAt = now
		if err := putJSON(bPointers, []byte(defID), ptr); err != nil {
			return err
		}
		outRev = newRev
		outPtr = ptr
		return nil
	})
	return outRev, outPtr, err
}

// SwitchActivePresentationRevision atomically updates ActivePointer to point to
// an existing presentation revision (e.g. rollback) without mutating any factual
// snapshot or historical message binding (D167, GV-04).
func (s *Store) SwitchActivePresentationRevision(defID string, expectedPointerVersion *int64, targetRev int64) (model.GeneratedViewActivePointer, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewActivePointer{}, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" || targetRev < 1 {
		return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: invalid definition_id or target_rev", ErrInvalidGeneratedView)
	}
	var outPtr model.GeneratedViewActivePointer
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		if bDefs == nil || bPointers == nil {
			return errors.New("storage: generated view buckets missing")
		}
		ptr, ok, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(defID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedPointerVersion != nil && ptr.PointerVersion != *expectedPointerVersion {
			return &VersionConflictError{
				Object:          "generated_view",
				TargetID:        defID,
				ExpectedVersion: *expectedPointerVersion,
				CurrentVersion:  ptr.PointerVersion,
				Current:         ptr,
			}
		}
		if bDefs.Get(defRevKey(defID, targetRev)) == nil {
			return ErrNotFound
		}
		ptr.ActivePresentationRev = targetRev
		ptr.PointerVersion++
		ptr.UpdatedAt = s.now()
		if err := putJSON(bPointers, []byte(defID), ptr); err != nil {
			return err
		}
		outPtr = ptr
		return nil
	})
	return outPtr, err
}

// AppendResultSnapshot stores a new immutable factual ResultSnapshot for an
// existing DefinitionID and optionally advances ActivePointer.ActiveSnapshotID.
// Historical message bindings and prior snapshots remain completely untouched.
func (s *Store) AppendResultSnapshot(req AppendResultSnapshotRequest) (model.GeneratedViewResultSnapshot, model.GeneratedViewActivePointer, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewResultSnapshot{}, model.GeneratedViewActivePointer{}, errors.New("storage: store is closed")
	}
	defID := strings.TrimSpace(req.DefinitionID)
	if defID == "" {
		return model.GeneratedViewResultSnapshot{}, model.GeneratedViewActivePointer{}, fmt.Errorf("%w: definition_id is required", ErrInvalidGeneratedView)
	}
	activate := req.Activate == nil || *req.Activate

	now := s.now()
	ptrBefore, foundPtr, err := s.GetGeneratedViewActivePointer(defID)
	if err != nil {
		return model.GeneratedViewResultSnapshot{}, model.GeneratedViewActivePointer{}, err
	}
	if !foundPtr {
		return model.GeneratedViewResultSnapshot{}, model.GeneratedViewActivePointer{}, ErrNotFound
	}
	verifier := req.BindingVerifier
	if verifier == nil && len(req.Bindings) > 0 {
		verifier = s.NewReflexRunBindingVerifier()
	}
	var bindRes model.ViewBindingResult
	if mismatchReason := checkBindingCoordsAgainstSource(req.Bindings, ptrBefore.SourceKey, false); mismatchReason != "" {
		bindRes = model.ViewBindingResult{
			Verified:      false,
			TrustLevel:    model.ViewTrustModelStatic,
			Status:        model.SnapshotStatusDegraded,
			DegradeReason: mismatchReason,
			Coverage:      model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: ptrBefore.SourceKey.WorkspaceID},
			ObservedAt:    now,
		}
	} else {
		bindRes = model.ResolveBlockBindings(req.Bindings, verifier, now)
	}
	if req.RequireVerified && !bindRes.Verified {
		return model.GeneratedViewResultSnapshot{}, model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %s", ErrUnverifiedExecutionClaim, bindRes.DegradeReason)
	}

	var outSnap model.GeneratedViewResultSnapshot
	var outPtr model.GeneratedViewActivePointer
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		if bDefs == nil || bSnaps == nil || bPointers == nil {
			return errors.New("storage: generated view buckets missing")
		}
		ptr, ok, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(defID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if req.ExpectedPointerVersion != nil && ptr.PointerVersion != *req.ExpectedPointerVersion {
			return &VersionConflictError{
				Object:          "generated_view",
				TargetID:        defID,
				ExpectedVersion: *req.ExpectedPointerVersion,
				CurrentVersion:  ptr.PointerVersion,
				Current:         ptr,
			}
		}

		compatRev := req.CompatiblePresentationRev
		if compatRev <= 0 {
			compatRev = ptr.ActivePresentationRev
		}
		if bDefs.Get(defRevKey(defID, compatRev)) == nil {
			return fmt.Errorf("%w: presentation rev %d not found", ErrNotFound, compatRev)
		}

		snapSeq, err := nextCounter(tx, keySeqGeneratedViewSnap)
		if err != nil {
			return err
		}
		snapID := fmt.Sprintf("gvsnap-%d", snapSeq)
		snap := model.GeneratedViewResultSnapshot{
			SnapshotID:                snapID,
			DefinitionID:              defID,
			CompatiblePresentationRev: compatRev,
			SourceKey:                 ptr.SourceKey,
			TrustLevel:                bindRes.TrustLevel,
			Status:                    bindRes.Status,
			ObservedAt:                bindRes.ObservedAt,
			Coverage:                  bindRes.Coverage,
			DegradeReason:             bindRes.DegradeReason,
			CreatedAt:                 now,
		}
		if snap.Coverage.WorkspaceID == "" {
			snap.Coverage.WorkspaceID = ptr.SourceKey.WorkspaceID
		}
		if bindRes.Verified && bindRes.Binding != nil {
			snap.SourceExecutionID = bindRes.Binding.SourceExecutionID
			bCopy := *bindRes.Binding
			bCopy.AllowedFields = slices.Clone(bindRes.Binding.AllowedFields)
			snap.Binding = &bCopy
			snap.Objects = slices.Clone(bindRes.Objects)
			snap.ApprovedFields = slices.Clone(bindRes.ApprovedFields)
			snap.ProjectedRows = bindRes.ProjectedRows
			snap.SummaryMetrics = cloneProjectedValueMap(bindRes.SummaryMetrics)
		} else if len(req.StaticMetrics) > 0 {
			snap.SummaryMetrics = cloneProjectedValueMap(req.StaticMetrics)
		}
		if err := snap.Validate(); err != nil {
			return fmt.Errorf("%w: snapshot: %v", ErrInvalidGeneratedView, err)
		}

		if err := putJSON(bSnaps, []byte(snapID), snap); err != nil {
			return err
		}
		if activate {
			ptr.ActiveSnapshotID = snapID
		}
		ptr.PointerVersion++
		ptr.UpdatedAt = now
		if err := putJSON(bPointers, []byte(defID), ptr); err != nil {
			return err
		}
		outSnap = snap
		outPtr = ptr
		return nil
	})
	return outSnap, outPtr, err
}

// ResolveHistoricalGeneratedView resolves a historical message block strictly to
// its immutable original presentation revision and original factual snapshot,
// regardless of subsequent active-pointer revisions or refreshes (D167, GV-01-1).
// It reads purely from local durable state with zero query or model execution.
func (s *Store) ResolveHistoricalGeneratedView(sourceKey model.GeneratedViewSourceKey) (model.ResolvedGeneratedView, error) {
	if s == nil || s.db == nil {
		return model.ResolvedGeneratedView{}, errors.New("storage: store is closed")
	}
	if err := sourceKey.Validate(); err != nil {
		return model.ResolvedGeneratedView{}, fmt.Errorf("%w: source_key: %v", ErrInvalidGeneratedView, err)
	}
	var out model.ResolvedGeneratedView
	err := s.db.View(func(tx *bbolt.Tx) error {
		bBindings := tx.Bucket(bucketGeneratedViewBindings)
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		if bBindings == nil || bDefs == nil || bSnaps == nil {
			return ErrNotFound
		}
		binding, ok, err := getJSON[model.GeneratedViewMessageBinding](bBindings, []byte(sourceKey.CanonicalKey()))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		defRev, ok, err := getJSON[model.GeneratedViewDefinitionRevision](bDefs, defRevKey(binding.DefinitionID, binding.OriginalPresentationRev))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		snap, ok, err := getJSON[model.GeneratedViewResultSnapshot](bSnaps, []byte(binding.OriginalSnapshotID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		out = model.ResolvedGeneratedView{
			Mode:            model.GeneratedViewReadHistorical,
			DefinitionID:    binding.DefinitionID,
			SourceKey:       binding.SourceKey,
			Presentation:    defRev,
			Snapshot:        snap,
			OfflineReadable: snap.Status != model.SnapshotStatusRevoked,
		}
		return nil
	})
	return out, err
}

// ResolveActiveGeneratedView resolves a DefinitionID through its mutable
// ActivePointer to the latest active presentation revision and active snapshot.
func (s *Store) ResolveActiveGeneratedView(defID string) (model.ResolvedGeneratedView, error) {
	if s == nil || s.db == nil {
		return model.ResolvedGeneratedView{}, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" {
		return model.ResolvedGeneratedView{}, fmt.Errorf("%w: definition_id is required", ErrInvalidGeneratedView)
	}
	var out model.ResolvedGeneratedView
	err := s.db.View(func(tx *bbolt.Tx) error {
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bSnaps := tx.Bucket(bucketGeneratedViewSnaps)
		if bPointers == nil || bDefs == nil || bSnaps == nil {
			return ErrNotFound
		}
		ptr, ok, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(defID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		defRev, ok, err := getJSON[model.GeneratedViewDefinitionRevision](bDefs, defRevKey(ptr.DefinitionID, ptr.ActivePresentationRev))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		snap, ok, err := getJSON[model.GeneratedViewResultSnapshot](bSnaps, []byte(ptr.ActiveSnapshotID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		out = model.ResolvedGeneratedView{
			Mode:            model.GeneratedViewReadActive,
			DefinitionID:    ptr.DefinitionID,
			SourceKey:       ptr.SourceKey,
			Presentation:    defRev,
			Snapshot:        snap,
			PointerVersion:  ptr.PointerVersion,
			OfflineReadable: snap.Status != model.SnapshotStatusRevoked,
		}
		return nil
	})
	return out, err
}

// ResolveActiveGeneratedViewBySource resolves the current active presentation
// and snapshot for the view anchored at sourceKey. Contrast with
// ResolveHistoricalGeneratedView(sourceKey), which always returns the original snapshot.
func (s *Store) ResolveActiveGeneratedViewBySource(sourceKey model.GeneratedViewSourceKey) (model.ResolvedGeneratedView, error) {
	binding, ok, err := s.GetGeneratedViewMessageBinding(sourceKey)
	if err != nil {
		return model.ResolvedGeneratedView{}, err
	}
	if !ok {
		return model.ResolvedGeneratedView{}, ErrNotFound
	}
	return s.ResolveActiveGeneratedView(binding.DefinitionID)
}

// GetGeneratedViewMessageBinding fetches the immutable historical message anchor.
func (s *Store) GetGeneratedViewMessageBinding(sourceKey model.GeneratedViewSourceKey) (model.GeneratedViewMessageBinding, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewMessageBinding{}, false, errors.New("storage: store is closed")
	}
	if err := sourceKey.Validate(); err != nil {
		return model.GeneratedViewMessageBinding{}, false, err
	}
	var out model.GeneratedViewMessageBinding
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewBindings)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewMessageBinding](b, []byte(sourceKey.CanonicalKey()))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// GetGeneratedViewActivePointer fetches the mutable active pointer for defID.
func (s *Store) GetGeneratedViewActivePointer(defID string) (model.GeneratedViewActivePointer, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewActivePointer{}, false, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" {
		return model.GeneratedViewActivePointer{}, false, nil
	}
	var out model.GeneratedViewActivePointer
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewPointers)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewActivePointer](b, []byte(defID))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// GetGeneratedViewDefinitionRevision fetches one specific immutable presentation revision.
func (s *Store) GetGeneratedViewDefinitionRevision(defID string, rev int64) (model.GeneratedViewDefinitionRevision, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewDefinitionRevision{}, false, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" || rev < 1 {
		return model.GeneratedViewDefinitionRevision{}, false, nil
	}
	var out model.GeneratedViewDefinitionRevision
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewDefs)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewDefinitionRevision](b, defRevKey(defID, rev))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListGeneratedViewDefinitionRevisions lists all immutable presentation revisions
// for defID in ascending revision order.
func (s *Store) ListGeneratedViewDefinitionRevisions(defID string) ([]model.GeneratedViewDefinitionRevision, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" {
		return []model.GeneratedViewDefinitionRevision{}, nil
	}
	out := make([]model.GeneratedViewDefinitionRevision, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewDefs)
		if b == nil {
			return nil
		}
		prefix := defRevPrefix(defID)
		c := b.Cursor()
		for k, v := c.Seek(prefix); k != nil && strings.HasPrefix(string(k), string(prefix)); k, v = c.Next() {
			var rev model.GeneratedViewDefinitionRevision
			if err := json.Unmarshal(v, &rev); err != nil {
				return fmt.Errorf("storage: unmarshal generated view def %q: %w", string(k), err)
			}
			out = append(out, rev)
		}
		return nil
	})
	slices.SortFunc(out, func(a, b model.GeneratedViewDefinitionRevision) int {
		return cmp.Compare(a.Revision, b.Revision)
	})
	return out, err
}

// GetGeneratedViewSnapshot fetches one immutable factual result snapshot by ID.
func (s *Store) GetGeneratedViewSnapshot(snapshotID string) (model.GeneratedViewResultSnapshot, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewResultSnapshot{}, false, errors.New("storage: store is closed")
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return model.GeneratedViewResultSnapshot{}, false, nil
	}
	var out model.GeneratedViewResultSnapshot
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewSnaps)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewResultSnapshot](b, []byte(snapshotID))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListGeneratedViewSnapshots lists all immutable snapshots belonging to defID
// ordered chronologically by SnapshotID sequence.
func (s *Store) ListGeneratedViewSnapshots(defID string) ([]model.GeneratedViewResultSnapshot, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" {
		return []model.GeneratedViewResultSnapshot{}, nil
	}
	out := make([]model.GeneratedViewResultSnapshot, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewSnaps)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var snap model.GeneratedViewResultSnapshot
			if err := json.Unmarshal(v, &snap); err != nil {
				return fmt.Errorf("storage: unmarshal generated view snap %q: %w", string(k), err)
			}
			if snap.DefinitionID == defID {
				out = append(out, snap)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.GeneratedViewResultSnapshot) int {
		return comparePrefixedID(a.SnapshotID, b.SnapshotID, "gvsnap-")
	})
	return out, err
}

// ListGeneratedViewsByWorkspace lists active view pointers scoped strictly to workspaceID.
func (s *Store) ListGeneratedViewsByWorkspace(workspaceID string) ([]model.GeneratedViewActivePointer, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		return []model.GeneratedViewActivePointer{}, nil
	}
	out := make([]model.GeneratedViewActivePointer, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewPointers)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var ptr model.GeneratedViewActivePointer
			if err := json.Unmarshal(v, &ptr); err != nil {
				return fmt.Errorf("storage: unmarshal generated view pointer %q: %w", string(k), err)
			}
			if ptr.SourceKey.WorkspaceID == ws {
				out = append(out, ptr)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.GeneratedViewActivePointer) int {
		return comparePrefixedID(a.DefinitionID, b.DefinitionID, "gvdef-")
	})
	return out, err
}

// StoreReflexBindingVerifier implements model.ViewBindingVerifier against real
// temporary reflex execution receipts persisted in Store. Forged or unknown
// execution IDs never match a persisted read-only receipt and therefore cannot
// obtain ViewTrustHostVerified (GV-01-2).
type StoreReflexBindingVerifier struct {
	store *Store
}

// NewReflexRunBindingVerifier returns a Store-backed ViewBindingVerifier.
func (s *Store) NewReflexRunBindingVerifier() *StoreReflexBindingVerifier {
	return &StoreReflexBindingVerifier{store: s}
}

// VerifyExecutionBinding checks bucketReflexRuns for an authenticated read-only
// execution matching req.SourceExecutionID, step, caller, segment, and workspace.
func (v *StoreReflexBindingVerifier) VerifyExecutionBinding(req model.ViewBindingRequest) (*model.VerifiedExecutionEvidence, error) {
	if v == nil || v.store == nil || v.store.db == nil {
		return nil, errors.New("reflex binding store unavailable")
	}
	runs, err := v.store.ListReflexRuns()
	if err != nil {
		return nil, err
	}
	var matchedRun *model.TemporaryReflexRunRecord
	for i := range runs {
		if runs[i].Result.RunID == req.SourceExecutionID {
			matchedRun = &runs[i]
			break
		}
	}
	if matchedRun == nil {
		return nil, ErrNotFound
	}
	res := matchedRun.Result
	if res.DryRun {
		return nil, errors.New("dry_run execution cannot verify snapshot")
	}
	if res.CallerKind != req.CallerKind {
		return nil, errors.New("caller_kind mismatch")
	}
	if matchedRun.CallerScope != "" {
		if matchedRun.CallerScope != req.CallerID {
			return nil, errors.New("caller_id mismatch")
		}
	} else if res.Source != req.CallerID {
		return nil, errors.New("caller_id mismatch")
	}
	if res.SegmentID != req.SegmentID {
		return nil, errors.New("segment_id mismatch")
	}
	if res.AttemptID != "" && req.TurnID != "" && res.AttemptID != req.TurnID {
		return nil, errors.New("turn_id mismatch")
	}

	var matchedStep *model.ReflexStepReceipt
	for i := range res.Steps {
		if res.Steps[i].ID == req.ResultStepID {
			matchedStep = &res.Steps[i]
			break
		}
	}
	if matchedStep == nil {
		return nil, errors.New("result_step_id not found in execution")
	}
	if matchedStep.Mutating {
		return nil, errors.New("mutating step cannot back view binding")
	}
	if matchedStep.Status != model.ReflexStepSucceeded {
		return nil, fmt.Errorf("step status %q is not succeeded", matchedStep.Status)
	}
	spec, known := model.LookupActionSpec(matchedStep.Op)
	if !known || spec.Mutating {
		return nil, fmt.Errorf("step op %q is not a registered read-only action", matchedStep.Op)
	}

	rows, availableFields, wsObserved, objects := extractStepProjection(matchedStep.Data)
	if wsObserved != "" && wsObserved != req.WorkspaceID {
		return nil, errors.New("execution workspace mismatch")
	}
	if wsObserved == "" {
		// Fail closed if execution receipt does not prove workspace ownership.
		return nil, errors.New("execution receipt lacks workspace attribution")
	}

	cov := model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: wsObserved}
	if matchedStep.Coverage != nil {
		cov = model.CoverageFromReflex(*matchedStep.Coverage, wsObserved, "")
	} else if len(rows) == 0 {
		cov.Status = model.CoverageEmpty
	} else {
		cov.Status = model.CoverageComplete
		cov.ScannedRecords = len(rows)
		cov.MatchedRecords = len(rows)
		cov.TotalKnown = len(rows)
	}

	observedAt := res.FinishedAt.UTC()
	if observedAt.IsZero() {
		observedAt = matchedRun.UpdatedAt.UTC()
	}

	return &model.VerifiedExecutionEvidence{
		ExecutionID:     res.RunID,
		StepID:          matchedStep.ID,
		ActionName:      matchedStep.Op,
		ReadOnly:        !matchedStep.Mutating,
		WorkspaceID:     wsObserved,
		SegmentID:       res.SegmentID,
		TurnID:          res.AttemptID,
		CallerKind:      res.CallerKind,
		CallerID:        req.CallerID,
		ObservedAt:      observedAt,
		Coverage:        cov,
		Objects:         objects,
		AvailableFields: availableFields,
		Rows:            rows,
	}, nil
}

func extractStepProjection(data any) ([]map[string]model.ProjectedValue, []string, string, []model.GeneratedViewObjectRef) {
	if data == nil {
		return nil, nil, "", nil
	}
	m, ok := data.(map[string]any)
	if !ok {
		return nil, nil, "", nil
	}
	wsID, _ := m["workspace_id"].(string)
	wsID = strings.TrimSpace(wsID)

	rawItems, _ := m["items"].([]any)
	if len(rawItems) == 0 {
		if tasks, ok := m["tasks"].([]any); ok {
			rawItems = tasks
		}
	}
	fieldSet := map[string]bool{}
	if declaredFields, ok := m["available_fields"].([]any); ok {
		for _, f := range declaredFields {
			if s, ok := f.(string); ok && strings.TrimSpace(s) != "" {
				fieldSet[strings.TrimSpace(s)] = true
			}
		}
	}
	rows := make([]map[string]model.ProjectedValue, 0, len(rawItems))
	var objects []model.GeneratedViewObjectRef

	for _, it := range rawItems {
		rec, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if wsID == "" {
			if rowWS, ok := rec["workspace_id"].(string); ok && strings.TrimSpace(rowWS) != "" {
				wsID = strings.TrimSpace(rowWS)
			}
		} else if rowWS, ok := rec["workspace_id"].(string); ok && strings.TrimSpace(rowWS) != "" && strings.TrimSpace(rowWS) != wsID {
			// Mixed workspace rows are rejected by clearing workspace attribution (fail-closed).
			return nil, nil, "", nil
		}
		row := make(map[string]model.ProjectedValue, len(rec))
		for k, v := range rec {
			fieldSet[k] = true
			row[k] = anyToProjectedValue(v)
		}
		rows = append(rows, row)
		if id, ok := rec["id"].(string); ok && strings.TrimSpace(id) != "" {
			obj := model.GeneratedViewObjectRef{
				ObjectKind:  "task",
				ObjectID:    strings.TrimSpace(id),
				WorkspaceID: wsID,
			}
			if ver, ok := rec["version"].(float64); ok && ver > 0 {
				obj.ObjectVersion = int64(ver)
			}
			objects = append(objects, obj)
		}
	}
	fields := make([]string, 0, len(fieldSet))
	for f := range fieldSet {
		fields = append(fields, f)
	}
	slices.Sort(fields)
	return rows, fields, wsID, objects
}

func anyToProjectedValue(v any) model.ProjectedValue {
	switch x := v.(type) {
	case nil:
		return model.ProjectedNull()
	case string:
		return model.ProjectedString(x)
	case bool:
		return model.ProjectedBool(x)
	case float64:
		return model.ProjectedNumber(x, strconv.FormatFloat(x, 'f', -1, 64))
	case int:
		return model.ProjectedNumber(float64(x), strconv.Itoa(x))
	case int64:
		return model.ProjectedNumber(float64(x), strconv.FormatInt(x, 10))
	case []any:
		list := make([]model.ProjectedValue, len(x))
		for i, el := range x {
			list[i] = anyToProjectedValue(el)
		}
		return model.ProjectedList(list...)
	default:
		return model.ProjectedString(fmt.Sprintf("%v", x))
	}
}
