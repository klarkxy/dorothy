package storage

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

// SegmentReachUnbounded indicates that all messages in a reachable segment are
// visible (not capped by a downstream fork anchor).
const SegmentReachUnbounded = math.MaxInt

var (
	bucketGeneratedViewRefs        = []byte("generated_view_refs")
	bucketGeneratedViewRefByReq    = []byte("generated_view_refs_by_req")
	bucketGeneratedViewProposals   = []byte("generated_view_proposals")
	bucketGeneratedViewRevocations = []byte("generated_view_revocations")
	bucketGeneratedViewBgReceipts  = []byte("generated_view_bg_receipts")

	keySeqGeneratedViewRef        = []byte("seq:gv_ref")
	keySeqGeneratedViewProposal   = []byte("seq:gv_prop")
	keySeqGeneratedViewRevocation = []byte("seq:gv_revocation")
	keySeqGeneratedViewBgReceipt  = []byte("seq:gv_bg_receipt")
)

// ParseSegmentMessageID parses a D162 per-segment message ID ("<seg-id>#<NNN>")
// into its segment ID and 1-based message sequence number.
func ParseSegmentMessageID(msgID string) (string, int, bool) {
	return parseSegMsgID(msgID)
}

// SaveFrozenGeneratedViewRef durably persists an explicit-send frozen reference
// and indexes it by RequestID. Duplicate RequestIDs fail closed with ErrAlreadyExists
// so an already-sent request can never drift or be overwritten (D168, GV-04-1).
func (s *Store) SaveFrozenGeneratedViewRef(ref model.FrozenGeneratedViewRef) (model.FrozenGeneratedViewRef, error) {
	if s == nil || s.db == nil {
		return model.FrozenGeneratedViewRef{}, errors.New("storage: store is closed")
	}
	if err := ref.Validate(); err != nil {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
	}
	now := s.now()
	if ref.FrozenAt.IsZero() {
		ref.FrozenAt = now
	}
	var out model.FrozenGeneratedViewRef
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bRefs, err := tx.CreateBucketIfNotExists(bucketGeneratedViewRefs)
		if err != nil {
			return err
		}
		bByReq, err := tx.CreateBucketIfNotExists(bucketGeneratedViewRefByReq)
		if err != nil {
			return err
		}
		if existingID := bByReq.Get([]byte(ref.RequestID)); existingID != nil {
			return fmt.Errorf("%w: request_id %q already bound to %s", ErrAlreadyExists, ref.RequestID, string(existingID))
		}
		if strings.TrimSpace(ref.RefID) == "" {
			seq, err := nextCounter(tx, keySeqGeneratedViewRef)
			if err != nil {
				return err
			}
			ref.RefID = fmt.Sprintf("gvref-%d", seq)
		} else if bRefs.Get([]byte(ref.RefID)) != nil {
			return fmt.Errorf("%w: ref_id %q already exists", ErrAlreadyExists, ref.RefID)
		}
		if err := putJSON(bRefs, []byte(ref.RefID), ref); err != nil {
			return err
		}
		if err := bByReq.Put([]byte(ref.RequestID), []byte(ref.RefID)); err != nil {
			return err
		}
		out = ref.Clone()
		return nil
	})
	return out, err
}

// DeleteFrozenGeneratedViewRef rolls back an uncommitted frozen reference when
// the accompanying explicit send fails before persisting its master message.
func (s *Store) DeleteFrozenGeneratedViewRef(refID string) error {
	if s == nil || s.db == nil {
		return errors.New("storage: store is closed")
	}
	refID = strings.TrimSpace(refID)
	if refID == "" {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		bRefs := tx.Bucket(bucketGeneratedViewRefs)
		bByReq := tx.Bucket(bucketGeneratedViewRefByReq)
		if bRefs == nil {
			return nil
		}
		if rec, ok, err := getJSON[model.FrozenGeneratedViewRef](bRefs, []byte(refID)); err == nil && ok {
			if bByReq != nil && rec.RequestID != "" {
				_ = bByReq.Delete([]byte(rec.RequestID))
			}
		}
		return bRefs.Delete([]byte(refID))
	})
}

// GetFrozenGeneratedViewRef fetches a frozen dialogue reference by RefID.
func (s *Store) GetFrozenGeneratedViewRef(refID string) (model.FrozenGeneratedViewRef, bool, error) {
	if s == nil || s.db == nil {
		return model.FrozenGeneratedViewRef{}, false, errors.New("storage: store is closed")
	}
	refID = strings.TrimSpace(refID)
	if refID == "" {
		return model.FrozenGeneratedViewRef{}, false, nil
	}
	var out model.FrozenGeneratedViewRef
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewRefs)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.FrozenGeneratedViewRef](b, []byte(refID))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// GetFrozenGeneratedViewRefByRequest fetches a frozen dialogue reference by send RequestID.
func (s *Store) GetFrozenGeneratedViewRefByRequest(requestID string) (model.FrozenGeneratedViewRef, bool, error) {
	if s == nil || s.db == nil {
		return model.FrozenGeneratedViewRef{}, false, errors.New("storage: store is closed")
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return model.FrozenGeneratedViewRef{}, false, nil
	}
	var out model.FrozenGeneratedViewRef
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		bByReq := tx.Bucket(bucketGeneratedViewRefByReq)
		bRefs := tx.Bucket(bucketGeneratedViewRefs)
		if bByReq == nil || bRefs == nil {
			return nil
		}
		refID := bByReq.Get([]byte(requestID))
		if len(refID) == 0 {
			return nil
		}
		rec, ok, err := getJSON[model.FrozenGeneratedViewRef](bRefs, refID)
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListFrozenGeneratedViewRefs lists persisted frozen references (optionally filtered by workspaceID).
func (s *Store) ListFrozenGeneratedViewRefs(workspaceID string) ([]model.FrozenGeneratedViewRef, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	ws := strings.TrimSpace(workspaceID)
	out := make([]model.FrozenGeneratedViewRef, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewRefs)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec model.FrozenGeneratedViewRef
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("storage: unmarshal frozen view ref %q: %w", string(k), err)
			}
			if ws == "" || rec.WorkspaceID == ws {
				out = append(out, rec)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.FrozenGeneratedViewRef) int {
		return comparePrefixedID(a.RefID, b.RefID, "gvref-")
	})
	return out, err
}

// SaveGeneratedViewRevisionProposal persists a new pending presentation revision proposal.
func (s *Store) SaveGeneratedViewRevisionProposal(prop model.GeneratedViewRevisionProposal) (model.GeneratedViewRevisionProposal, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewRevisionProposal{}, errors.New("storage: store is closed")
	}
	if strings.TrimSpace(prop.DefinitionID) == "" {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: definition_id is required", ErrInvalidGeneratedView)
	}
	if err := prop.SourceKey.Validate(); err != nil {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: source_key: %v", ErrInvalidGeneratedView, err)
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(prop.ProposedLayout.SchemaVersion) {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: %d", ErrUnsupportedViewSchema, prop.ProposedLayout.SchemaVersion)
	}
	if err := prop.ProposedLayout.Validate(); err != nil {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: proposed_layout: %v", ErrInvalidGeneratedView, err)
	}

	now := s.now()
	if prop.Status == "" {
		prop.Status = model.ProposalStatusPending
	}
	if prop.CreatedAt.IsZero() {
		prop.CreatedAt = now
	}
	prop.UpdatedAt = now

	var out model.GeneratedViewRevisionProposal
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bProps, err := tx.CreateBucketIfNotExists(bucketGeneratedViewProposals)
		if err != nil {
			return err
		}
		if strings.TrimSpace(prop.ProposalID) == "" {
			seq, err := nextCounter(tx, keySeqGeneratedViewProposal)
			if err != nil {
				return err
			}
			prop.ProposalID = fmt.Sprintf("gvprop-%d", seq)
		}
		if err := putJSON(bProps, []byte(prop.ProposalID), prop); err != nil {
			return err
		}
		out = prop
		return nil
	})
	return out, err
}

// GetGeneratedViewRevisionProposal fetches a presentation revision proposal by ID.
func (s *Store) GetGeneratedViewRevisionProposal(proposalID string) (model.GeneratedViewRevisionProposal, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewRevisionProposal{}, false, errors.New("storage: store is closed")
	}
	proposalID = strings.TrimSpace(proposalID)
	if proposalID == "" {
		return model.GeneratedViewRevisionProposal{}, false, nil
	}
	var out model.GeneratedViewRevisionProposal
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewProposals)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.GeneratedViewRevisionProposal](b, []byte(proposalID))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListGeneratedViewRevisionProposals lists all proposals for defID (or all if defID is empty).
func (s *Store) ListGeneratedViewRevisionProposals(defID string) ([]model.GeneratedViewRevisionProposal, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	out := make([]model.GeneratedViewRevisionProposal, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewProposals)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var prop model.GeneratedViewRevisionProposal
			if err := json.Unmarshal(v, &prop); err != nil {
				return fmt.Errorf("storage: unmarshal proposal %q: %w", string(k), err)
			}
			if defID == "" || prop.DefinitionID == defID {
				out = append(out, prop)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.GeneratedViewRevisionProposal) int {
		return comparePrefixedID(a.ProposalID, b.ProposalID, "gvprop-")
	})
	return out, err
}

// AcceptGeneratedViewRevisionProposalAtomic atomically verifies optional
// segment control version and expectedPointerVersion against the view's
// ActivePointer inside a single bbolt write transaction:
//   - If expectedControlVersion is provided, verifies the target segment is
//     non-terminal, not taken over by another controller, and matches the
//     expected ControlVersion inside the same transaction (zero TOCTOU).
//   - If expectedPointerVersion matches: appends a new immutable presentation revision,
//     advances ActivePointer.ActivePresentationRev and PointerVersion, marks the proposal
//     accepted, and NEVER mutates any factual snapshot or historical message binding.
//   - If expectedPointerVersion mismatches (e.g. concurrent edit by another client):
//     preserves the losing client's draft proposal as status="conflict" with
//     ConflictDraftPreserved=true and returns *VersionConflictError (GV-04-1).
func (s *Store) AcceptGeneratedViewRevisionProposalAtomic(
	proposalID string,
	expectedPointerVersion int64,
	acceptedBy string,
	controlSegID string,
	expectedControlVersion *int64,
	callerIsMaster bool,
) (model.GeneratedViewDefinitionRevision, model.GeneratedViewActivePointer, model.GeneratedViewRevisionProposal, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, model.GeneratedViewRevisionProposal{}, errors.New("storage: store is closed")
	}
	proposalID = strings.TrimSpace(proposalID)
	if proposalID == "" {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: proposal_id is required", ErrInvalidGeneratedView)
	}
	if expectedPointerVersion < 1 {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: expected_pointer_version must be >= 1", ErrInvalidGeneratedView)
	}

	var outRev model.GeneratedViewDefinitionRevision
	var outPtr model.GeneratedViewActivePointer
	var outProp model.GeneratedViewRevisionProposal
	var conflictErr *VersionConflictError

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bProps := tx.Bucket(bucketGeneratedViewProposals)
		bDefs := tx.Bucket(bucketGeneratedViewDefs)
		bPointers := tx.Bucket(bucketGeneratedViewPointers)
		if bProps == nil || bDefs == nil || bPointers == nil {
			return ErrNotFound
		}
		prop, ok, err := getJSON[model.GeneratedViewRevisionProposal](bProps, []byte(proposalID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if prop.Status != model.ProposalStatusPending {
			return fmt.Errorf("%w: proposal %q is in status %q", ErrControlConflict, proposalID, prop.Status)
		}
		if prop.Diff.RequiresRebind {
			return fmt.Errorf("%w: proposal %q requires query rebind confirmation", ErrControlConflict, proposalID)
		}

		if expectedControlVersion != nil {
			segToCheck := strings.TrimSpace(controlSegID)
			if segToCheck == "" {
				segToCheck = prop.SourceKey.SegmentID
			}
			if ctrlErr := verifySegmentControlInTx(tx, segToCheck, *expectedControlVersion, callerIsMaster); ctrlErr != nil {
				return ctrlErr
			}
		}

		ptr, ok, err := getJSON[model.GeneratedViewActivePointer](bPointers, []byte(prop.DefinitionID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}

		now := s.now()
		if ptr.PointerVersion != expectedPointerVersion || (prop.BasePointerVersion > 0 && ptr.PointerVersion != prop.BasePointerVersion) {
			// Preserve the losing client's draft durably as conflict instead of overwriting!
			prop.Status = model.ProposalStatusConflict
			prop.ConflictPointerVersion = ptr.PointerVersion
			prop.ConflictDraftPreserved = true
			prop.UpdatedAt = now
			if err := putJSON(bProps, []byte(prop.ProposalID), prop); err != nil {
				return err
			}
			outPtr = ptr
			outProp = prop
			conflictErr = &VersionConflictError{
				Object:          "generated_view",
				TargetID:        prop.DefinitionID,
				ExpectedVersion: expectedPointerVersion,
				CurrentVersion:  ptr.PointerVersion,
				Current:         ptr,
			}
			return nil
		}

		parentRev, ok, err := getJSON[model.GeneratedViewDefinitionRevision](bDefs, defRevKey(prop.DefinitionID, ptr.ActivePresentationRev))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}

		newRevNo := ptr.LatestPresentationRev + 1
		prov := parentRev.Provenance
		if prop.ProposedLayout.Degraded {
			prov.TrustLevel = model.ViewTrustDegraded
			if len(prop.ProposedLayout.DegradeReasons) > 0 {
				prov.DegradeReason = strings.Join(prop.ProposedLayout.DegradeReasons, "; ")
			}
		}

		createdBy := strings.TrimSpace(acceptedBy)
		if createdBy == "" {
			createdBy = strings.TrimSpace(prop.ProposedBy)
		}
		newRev := model.GeneratedViewDefinitionRevision{
			DefinitionID:    prop.DefinitionID,
			Revision:        newRevNo,
			SchemaVersion:   prop.ProposedLayout.SchemaVersion,
			SourceKey:       ptr.SourceKey,
			Provenance:      prov,
			RawSource:       prop.ProposedRawSource,
			Layout:          prop.ProposedLayout,
			ControlIDs:      stableControlIDs(prop.ProposedLayout.Controls),
			FieldMappings:   slices.Clone(prop.ProposedLayout.FieldMappings),
			RedactedSummary: prop.ProposedLayout.RedactedSummary,
			ParentRevision:  ptr.ActivePresentationRev,
			ChangeSummary:   strings.TrimSpace(prop.ChangeSummary),
			CreatedBy:       createdBy,
			CreatedAt:       now,
		}
		if err := newRev.Validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidGeneratedView, err)
		}
		if err := putJSON(bDefs, defRevKey(prop.DefinitionID, newRevNo), newRev); err != nil {
			return err
		}

		ptr.LatestPresentationRev = newRevNo
		ptr.ActivePresentationRev = newRevNo
		ptr.PointerVersion++
		ptr.UpdatedAt = now
		if err := putJSON(bPointers, []byte(prop.DefinitionID), ptr); err != nil {
			return err
		}

		prop.Status = model.ProposalStatusAccepted
		prop.AcceptedRevision = newRevNo
		prop.UpdatedAt = now
		if err := putJSON(bProps, []byte(prop.ProposalID), prop); err != nil {
			return err
		}

		outRev = newRev
		outPtr = ptr
		outProp = prop
		return nil
	})
	if err != nil {
		return model.GeneratedViewDefinitionRevision{}, model.GeneratedViewActivePointer{}, model.GeneratedViewRevisionProposal{}, err
	}
	if conflictErr != nil {
		return outRev, outPtr, outProp, conflictErr
	}
	return outRev, outPtr, outProp, nil
}

// SwitchActivePresentationRevisionWithControlAtomic atomically verifies optional
// segment control version and expectedPointerVersion before switching
// ActivePointer.ActivePresentationRev inside a single bbolt write transaction.
func (s *Store) SwitchActivePresentationRevisionWithControlAtomic(
	defID string,
	expectedPointerVersion int64,
	targetRev int64,
	controlSegID string,
	expectedControlVersion *int64,
	callerIsMaster bool,
) (model.GeneratedViewActivePointer, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewActivePointer{}, errors.New("storage: store is closed")
	}
	defID = strings.TrimSpace(defID)
	if defID == "" || targetRev < 1 || expectedPointerVersion < 1 {
		return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: invalid definition_id, target_rev, or expected_pointer_version", ErrInvalidGeneratedView)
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
		if expectedControlVersion != nil {
			segToCheck := strings.TrimSpace(controlSegID)
			if segToCheck == "" {
				segToCheck = ptr.SourceKey.SegmentID
			}
			if ctrlErr := verifySegmentControlInTx(tx, segToCheck, *expectedControlVersion, callerIsMaster); ctrlErr != nil {
				return ctrlErr
			}
		}
		if ptr.PointerVersion != expectedPointerVersion {
			return &VersionConflictError{
				Object:          "generated_view",
				TargetID:        defID,
				ExpectedVersion: expectedPointerVersion,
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

func verifySegmentControlInTx(tx *bbolt.Tx, segmentID string, expectedControlVersion int64, callerIsMaster bool) error {
	node, br, err := resolveSegmentOrRefTx(tx, segmentID)
	if err != nil {
		return err
	}
	if node.IsTerminal() {
		return ErrSegmentSealed
	}
	curVer := effectiveControlVersionForSegment(br, node)
	if expectedControlVersion > 0 && curVer != expectedControlVersion {
		return fmt.Errorf("%w: segment %q control version drifted (expected v%d, current v%d)", ErrControlConflict, node.SegmentID, expectedControlVersion, curVer)
	}
	takenOver, takenBy := isSegmentTakenOver(br, node)
	if takenOver && !callerIsMaster {
		return fmt.Errorf("%w: segment %q is taken over by %s", ErrTakeoverActive, node.SegmentID, takenBy)
	}
	return nil
}

// RejectGeneratedViewRevisionProposalAtomic marks a pending proposal as rejected.
func (s *Store) RejectGeneratedViewRevisionProposalAtomic(proposalID, reason string) (model.GeneratedViewRevisionProposal, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewRevisionProposal{}, errors.New("storage: store is closed")
	}
	proposalID = strings.TrimSpace(proposalID)
	if proposalID == "" {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: proposal_id is required", ErrInvalidGeneratedView)
	}
	var out model.GeneratedViewRevisionProposal
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bProps := tx.Bucket(bucketGeneratedViewProposals)
		if bProps == nil {
			return ErrNotFound
		}
		prop, ok, err := getJSON[model.GeneratedViewRevisionProposal](bProps, []byte(proposalID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if prop.Status != model.ProposalStatusPending && prop.Status != model.ProposalStatusConflict {
			return fmt.Errorf("%w: proposal %q is already %q", ErrControlConflict, proposalID, prop.Status)
		}
		prop.Status = model.ProposalStatusRejected
		prop.RejectReason = strings.TrimSpace(reason)
		prop.UpdatedAt = s.now()
		if err := putJSON(bProps, []byte(prop.ProposalID), prop); err != nil {
			return err
		}
		out = prop
		return nil
	})
	return out, err
}

// SaveGeneratedViewRevocation durably persists an access revocation without
// mutating any immutable snapshot or sealed segment record (GV-04-1).
func (s *Store) SaveGeneratedViewRevocation(rev model.GeneratedViewAccessRevocation) (model.GeneratedViewAccessRevocation, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewAccessRevocation{}, errors.New("storage: store is closed")
	}
	rev.GrantID = strings.TrimSpace(rev.GrantID)
	rev.DefinitionID = strings.TrimSpace(rev.DefinitionID)
	rev.SnapshotID = strings.TrimSpace(rev.SnapshotID)
	rev.ObjectID = strings.TrimSpace(rev.ObjectID)
	rev.WorkspaceID = strings.TrimSpace(rev.WorkspaceID)
	rev.CallerID = strings.TrimSpace(rev.CallerID)
	rev.Reason = strings.TrimSpace(rev.Reason)
	rev.RevokedBy = strings.TrimSpace(rev.RevokedBy)
	if rev.GrantID == "" && rev.DefinitionID == "" && rev.SnapshotID == "" &&
		rev.ObjectID == "" && rev.WorkspaceID == "" && rev.CallerID == "" {
		return model.GeneratedViewAccessRevocation{}, fmt.Errorf("%w: revocation requires at least one selector", ErrInvalidGeneratedView)
	}
	if rev.RevokedAt.IsZero() {
		rev.RevokedAt = s.now()
	}

	var out model.GeneratedViewAccessRevocation
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketGeneratedViewRevocations)
		if err != nil {
			return err
		}
		if strings.TrimSpace(rev.RevocationID) == "" {
			seq, err := nextCounter(tx, keySeqGeneratedViewRevocation)
			if err != nil {
				return err
			}
			rev.RevocationID = fmt.Sprintf("gvrev-%d", seq)
		}
		if err := putJSON(b, []byte(rev.RevocationID), rev); err != nil {
			return err
		}
		out = rev
		return nil
	})
	return out, err
}

// FindMatchingGeneratedViewRevocation checks whether any persisted revocation
// blocks the supplied (grant, definition, snapshot, object, workspace, caller) tuple.
func (s *Store) FindMatchingGeneratedViewRevocation(
	grantID, defID, snapID, objectID, workspaceID, callerID string,
) (model.GeneratedViewAccessRevocation, bool, error) {
	if s == nil || s.db == nil {
		return model.GeneratedViewAccessRevocation{}, false, errors.New("storage: store is closed")
	}
	var matched model.GeneratedViewAccessRevocation
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewRevocations)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			if found {
				return nil
			}
			var rev model.GeneratedViewAccessRevocation
			if err := json.Unmarshal(v, &rev); err != nil {
				return fmt.Errorf("storage: unmarshal revocation %q: %w", string(k), err)
			}
			if rev.Matches(grantID, defID, snapID, objectID, workspaceID, callerID) {
				matched = rev
				found = true
			}
			return nil
		})
	})
	return matched, found, err
}

// SaveBackgroundViewReceipt durably archives a background segment/task receipt
// without altering any foreground segment or active view pointer (GV-04).
func (s *Store) SaveBackgroundViewReceipt(rec model.BackgroundViewReceipt) (model.BackgroundViewReceipt, error) {
	if s == nil || s.db == nil {
		return model.BackgroundViewReceipt{}, errors.New("storage: store is closed")
	}
	rec.SourceSegmentID = strings.TrimSpace(rec.SourceSegmentID)
	rec.SourceWorkspaceID = strings.TrimSpace(rec.SourceWorkspaceID)
	if rec.SourceSegmentID == "" {
		return model.BackgroundViewReceipt{}, fmt.Errorf("%w: source_segment_id is required", ErrInvalidGeneratedView)
	}
	if rec.RecordedAt.IsZero() {
		rec.RecordedAt = s.now()
	}
	rec.ForegroundPreserved = true

	var out model.BackgroundViewReceipt
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketGeneratedViewBgReceipts)
		if err != nil {
			return err
		}
		if strings.TrimSpace(rec.ReceiptID) == "" {
			seq, err := nextCounter(tx, keySeqGeneratedViewBgReceipt)
			if err != nil {
				return err
			}
			rec.ReceiptID = fmt.Sprintf("gvbg-%d", seq)
		}
		if err := putJSON(b, []byte(rec.ReceiptID), rec); err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// ListBackgroundViewReceipts lists archived background view receipts (optionally filtered by segmentID).
func (s *Store) ListBackgroundViewReceipts(segmentID string) ([]model.BackgroundViewReceipt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	segID := strings.TrimSpace(segmentID)
	out := make([]model.BackgroundViewReceipt, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewBgReceipts)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec model.BackgroundViewReceipt
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("storage: unmarshal bg receipt %q: %w", string(k), err)
			}
			if segID == "" || rec.SourceSegmentID == segID {
				out = append(out, rec)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.BackgroundViewReceipt) int {
		return comparePrefixedID(a.ReceiptID, b.ReceiptID, "gvbg-")
	})
	return out, err
}

// ListGeneratedViewBindingsBySegment lists all immutable historical message bindings
// anchored in segmentID, ordered deterministically by canonical source key.
func (s *Store) ListGeneratedViewBindingsBySegment(segmentID string) ([]model.GeneratedViewMessageBinding, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return []model.GeneratedViewMessageBinding{}, nil
	}
	out := make([]model.GeneratedViewMessageBinding, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketGeneratedViewBindings)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var binding model.GeneratedViewMessageBinding
			if err := json.Unmarshal(v, &binding); err != nil {
				return fmt.Errorf("storage: unmarshal generated view binding %q: %w", string(k), err)
			}
			if binding.SourceKey.SegmentID == segID {
				out = append(out, binding)
			}
			return nil
		})
	})
	slices.SortFunc(out, func(a, b model.GeneratedViewMessageBinding) int {
		return cmp.Compare(a.SourceKey.CanonicalKey(), b.SourceKey.CanonicalKey())
	})
	return out, err
}

// ComputeSegmentReachability walks the Segment DAG backward from startSegID (or
// branch ref) in a single read transaction and returns the exact map of
// reachableSegmentID -> maxVisibleMsgSeq (SegmentReachUnbounded means all messages
// in that segment are visible; 0 means no messages in that segment are visible).
//
// Invariants enforced (D159–D165, GV-04-2):
//   - Cancelled/discarded branches are NEVER reachable from other segments.
//   - Unmerged sibling branches are NEVER reachable.
//   - ForkFromMsgID strictly caps parent visibility so messages appended to the
//     parent AFTER the fork anchor are unreachable.
//   - Hot merges appended to a parent AFTER a child's fork anchor are unreachable
//     from that child.
//   - Dream segments can ONLY reach sealed non-dream segments reachable from
//     refs/heads/main.
func (s *Store) ComputeSegmentReachability(startIDOrRef string) (map[string]int, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	raw := strings.TrimSpace(startIDOrRef)
	if raw == "" {
		return nil, fmt.Errorf("%w: segment_id is required", ErrInvalidGeneratedView)
	}

	var result map[string]int
	err := s.db.View(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		if bs == nil || bb == nil {
			return ErrNotFound
		}

		// Special case: "dream" ref may not have an active head node yet.
		norm := model.NormalizeBranchRef(raw)
		if norm == "dream" {
			result = computeDreamReachabilityTx(tx)
			return nil
		}

		startNode, _, rErr := resolveSegmentOrRefTx(tx, raw)
		if rErr != nil {
			return rErr
		}
		if startNode.Role == model.SegmentRoleDream {
			result = computeDreamReachabilityTx(tx)
			return nil
		}

		result = computeReachabilityFromNodeTx(bs, startNode)
		return nil
	})
	return result, err
}

func computeDreamReachabilityTx(tx *bbolt.Tx) map[string]int {
	bb := tx.Bucket(bucketBranches)
	bs := tx.Bucket(bucketSegments)
	out := make(map[string]int)
	if bb == nil || bs == nil {
		return out
	}
	mainBr, ok, err := getJSON[model.BranchRefState](bb, []byte("main"))
	if err != nil || !ok || strings.TrimSpace(mainBr.HeadSegmentID) == "" {
		return out
	}
	headNode, hasHead, err := getJSON[model.SegmentNode](bs, []byte(mainBr.HeadSegmentID))
	if err != nil || !hasHead {
		return out
	}
	allFromMain := computeReachabilityFromNodeTx(bs, headNode)
	for segID, limit := range allFromMain {
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil || !ok {
			continue
		}
		if node.Status == model.SegmentStatusSealed && node.Role != model.SegmentRoleDream {
			out[segID] = limit
		}
	}
	return out
}

func computeReachabilityFromNodeTx(bs *bbolt.Bucket, startNode model.SegmentNode) map[string]int {
	type item struct {
		segID string
		limit int
	}
	best := make(map[string]int)
	best[startNode.SegmentID] = SegmentReachUnbounded
	queue := []item{{segID: startNode.SegmentID, limit: SegmentReachUnbounded}}

	enqueue := func(segID string, limit int) {
		if prev, seen := best[segID]; seen && limit <= prev {
			return
		}
		best[segID] = limit
		queue = append(queue, item{segID: segID, limit: limit})
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.limit < best[cur.segID] {
			continue
		}
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(cur.segID))
		if err != nil || !ok {
			continue
		}

		// 1. Traverse causal parent edge respecting ForkFromMsgID boundary (fail closed).
		// Only a ForkTriggerRotate successor of a sealed predecessor inherits unbounded
		// parent visibility without a ForkFromMsgID anchor; all other forks must positively
		// anchor a message in parentID or remain capped at 0 so a merged/child branch can
		// never widen a bounded ancestor back to unbounded visibility.
		if parentID := strings.TrimSpace(node.ParentSegmentID); parentID != "" {
			if pNode, pOK, pErr := getJSON[model.SegmentNode](bs, []byte(parentID)); pErr == nil && pOK {
				if pNode.Role != model.SegmentRoleDream && pNode.Status != model.SegmentStatusCancelled {
					parentLimit := 0
					if forkSeg, forkSeq, parsed := parseSegMsgID(node.ForkFromMsgID); parsed && forkSeg == parentID {
						parentLimit = forkSeq
					} else if node.ForkTrigger == model.ForkTriggerRotate && pNode.Status == model.SegmentStatusSealed {
						parentLimit = SegmentReachUnbounded
					}
					enqueue(parentID, parentLimit)
				}
			}
		}

		// 2. Traverse merged sealed branch edges respecting post-fork-anchor merge order.
		for _, mID := range node.MergedSegments {
			mID = strings.TrimSpace(mID)
			if mID == "" {
				continue
			}
			mNode, mOK, mErr := getJSON[model.SegmentNode](bs, []byte(mID))
			if mErr != nil || !mOK {
				continue
			}
			if mNode.Role == model.SegmentRoleDream || mNode.Status != model.SegmentStatusSealed {
				continue
			}
			// If cur.segID is itself capped at cur.limit by a downstream fork anchor,
			// fail closed: ONLY traverse a merged branch when MergedInto positively proves
			// it was merged into cur.segID at or before cur.limit!
			if cur.limit < SegmentReachUnbounded {
				mergeSeg, mergeSeq, parsed := parseSegMsgID(mNode.MergedInto)
				if !parsed || mergeSeg != cur.segID || mergeSeq > cur.limit {
					continue
				}
			}
			enqueue(mID, SegmentReachUnbounded)
		}
	}

	return best
}
