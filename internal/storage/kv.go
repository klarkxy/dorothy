// Package storage implements Dorothy's Phase 1 persistence layer: an embedded
// bbolt key-value Store for structured state/queues and a daily append-only
// Markdown HistoryLog for conversational history.
package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

var (
	// ErrNotFound is returned when a requested entity ID does not exist in Store.
	ErrNotFound = errors.New("storage: not found")

	// ErrVersionConflict is returned by ApplyDreamOps when CognitionStoreVersion
	// changed between reading the snapshot and committing dream operations (D37).
	ErrVersionConflict = errors.New("storage: cognition store version conflict")

	// ErrUnverifiedIntentExists is returned by BeginWriteIntent when an earlier
	// dispatched write intent for the same action/target has not yet been verified (V2-12).
	ErrUnverifiedIntentExists = errors.New("storage: unverified write intent exists for target")

	// ErrIntentAlreadyConfirmed is returned by BeginWriteIntent when an intent
	// with the same composite key has already been confirmed (V2-12).
	ErrIntentAlreadyConfirmed = errors.New("storage: write intent already confirmed")

	// ErrIntentCancelled is returned by BeginWriteIntent when an intent with the
	// same composite key was already cancelled (V2-12).
	ErrIntentCancelled = errors.New("storage: write intent was cancelled")

	// ErrObjectVersionConflict is returned when an optimistic expected_version check fails (V2-47).
	ErrObjectVersionConflict = errors.New("storage: object version conflict")

	// ErrRequestIDConflict is returned when a duplicate (client_id, request_id) is reused with different parameters (V2-47).
	ErrRequestIDConflict = errors.New("storage: request_id already used with different parameters")

	// ErrWorktreeLeaseConflict is returned when a local working copy is already held by another segment or needs verification (D164, V2-49).
	ErrWorktreeLeaseConflict = errors.New("storage: worktree write lease conflict")

	// ErrAlreadyExists is returned when CreateTask is called with an ID that already exists.
	ErrAlreadyExists = errors.New("storage: entity already exists")

	// ErrTaskNeedsVerification is returned when a task requiring worktree verification is advanced before verification completes (V2-49).
	ErrTaskNeedsVerification = errors.New("storage: task requires verification before status transition")

	// ErrSegmentSealed is returned when attempting to write to, take over, steer, or re-seal a sealed/cancelled segment (D160, D162, V2-61, V2-70).
	ErrSegmentSealed = errors.New("storage: segment is sealed or cancelled")

	// ErrSegmentNotSealed is returned when attempting to merge a segment before it has been sealed with a handoff (D161).
	ErrSegmentNotSealed = errors.New("storage: segment must be sealed before merge")

	// ErrControlConflict is returned when a segment control transition is invalid for the current controller state (V2-61).
	ErrControlConflict = errors.New("storage: segment control state conflict")

	// ErrTakeoverActive is returned when parent dispatch, auto-merge, or steer is blocked by an active master takeover (V2-61).
	ErrTakeoverActive = errors.New("storage: branch is currently taken over by master")

	// ErrPendingSteers is returned when attempting to seal a segment that still has unconsumed soft/interrupt steering entries (D164, V2-61).
	ErrPendingSteers = errors.New("storage: segment has unconsumed pending steer instructions")

	// ErrDreamReadOnly is returned when attempting to mutate, fork from, or take over the read-only dream ref (D159).
	ErrDreamReadOnly = errors.New("storage: dream ref is read-only")

	// ErrStaleAttemptEpoch is returned when a callback or update arrives from a sealed or superseded task attempt (V2-13, V2-53, V2-67).
	ErrStaleAttemptEpoch = errors.New("storage: stale task attempt or epoch")

	// ErrTaskTerminal is returned when attempting to mutate or re-dispatch a completed or cancelled task (V2-13, V2-52).
	ErrTaskTerminal = errors.New("storage: task is already in terminal state")

	// ErrPendingOpUnverified is returned when an unverified external write or active local write blocks replay or concurrent takeover (V2-12, V2-55, V2-67).
	ErrPendingOpUnverified = errors.New("storage: unverified pending external operation blocks action")
)

var (
	bucketAgreements             = []byte("agreements")
	bucketCognitions             = []byte("cognitions")
	bucketReminders              = []byte("reminders")
	bucketReminderTriggers       = []byte("reminder_triggers")
	bucketQueue                  = []byte("queue")
	bucketIntents                = []byte("intents")
	bucketReflexRuns             = []byte("reflex_runs")
	bucketReflexGrants           = []byte("reflex_grants")
	bucketReflexCandidates       = []byte("reflex_candidates")
	bucketReflexRules            = []byte("reflex_rules")
	bucketReflexRuleRuns         = []byte("reflex_rule_runs")
	bucketReflexJudgments        = []byte("reflex_judgments")
	bucketSegment                = []byte("segment")
	bucketSegments               = []byte("segments")
	bucketDream                  = []byte("dream")
	bucketMeta                   = []byte("meta")
	bucketWorkspaces             = []byte("workspaces")
	bucketBranches               = []byte("branches")
	bucketTasks                  = []byte("tasks")
	bucketTaskAttempts           = []byte("task_attempts")
	bucketRequestLedger          = []byte("request_ledger")
	bucketNotifications          = []byte("notifications")
	bucketCapabilities           = []byte("capabilities")
	bucketCapabilityWaits        = []byte("capability_waits")
	bucketWaitTickets            = []byte("wait_tickets")
	bucketWaitEarlyReceipts      = []byte("wait_early_receipts")
	bucketWaitJudgments          = []byte("wait_judgments")
	bucketGeneratedViewDefs      = []byte("generated_view_defs")
	bucketGeneratedViewSnaps     = []byte("generated_view_snaps")
	bucketGeneratedViewBindings  = []byte("generated_view_bindings")
	bucketGeneratedViewPointers  = []byte("generated_view_pointers")
	bucketGeneratedViewStreamMap = []byte("generated_view_stream_map")

	keySeqAgreement         = []byte("seq:agreement")
	keySeqCognition         = []byte("seq:cognition")
	keySeqReminder          = []byte("seq:reminder")
	keySeqQueue             = []byte("seq:queue")
	keySeqSegment           = []byte("seq:segment")
	keySeqSteer             = []byte("seq:steer")
	keySeqWorkspace         = []byte("seq:workspace")
	keySeqTask              = []byte("seq:task")
	keySeqTaskAttempt       = []byte("seq:task_attempt")
	keySeqNotification      = []byte("seq:notification")
	keySeqReflexGrant       = []byte("seq:reflex_grant")
	keySeqReflexCandidate   = []byte("seq:reflex_candidate")
	keySeqReflexRule        = []byte("seq:reflex_rule")
	keySeqReflexRuleRun     = []byte("seq:reflex_rule_run")
	keySeqReflexJudgment    = []byte("seq:reflex_judgment")
	keySeqWaitTicket        = []byte("seq:wait_ticket")
	keySeqWaitReceipt       = []byte("seq:wait_receipt")
	keySeqWaitJudgment      = []byte("seq:wait_judgment")
	keyWaitTicketCounters   = []byte("wait_ticket:counters")
	keySeqGeneratedViewDef  = []byte("seq:gv_def")
	keySeqGeneratedViewSnap = []byte("seq:gv_snap")
	keyAgreementVer         = []byte("ver:agreement")

	keySegmentCurrent = []byte("current")
	keyDreamState     = []byte("state")
)

var allBuckets = [][]byte{
	bucketAgreements,
	bucketCognitions,
	bucketReminders,
	bucketReminderTriggers,
	bucketQueue,
	bucketIntents,
	bucketReflexRuns,
	bucketReflexGrants,
	bucketReflexCandidates,
	bucketReflexRules,
	bucketReflexRuleRuns,
	bucketReflexJudgments,
	bucketSegment,
	bucketSegments,
	bucketDream,
	bucketMeta,
	bucketWorkspaces,
	bucketBranches,
	bucketTasks,
	bucketTaskAttempts,
	bucketRequestLedger,
	bucketNotifications,
	bucketCapabilities,
	bucketCapabilityWaits,
	bucketWaitTickets,
	bucketWaitEarlyReceipts,
	bucketWaitJudgments,
	bucketGeneratedViewDefs,
	bucketGeneratedViewSnaps,
	bucketGeneratedViewBindings,
	bucketGeneratedViewPointers,
	bucketGeneratedViewStreamMap,
	bucketIdxRemindersDue,
	bucketIdxReminderTriggersIncomp,
	bucketIdxReflexRulesDue,
	bucketIdxReflexRuleRunsIncomplete,
	bucketIdxWaitTicketsDeadline,
	bucketIdxWaitTicketsPendingResume,
}

// Store wraps a single-file bbolt database for Dorothy's structured state,
// versioned cognitions, reminders, and persistent main queue.
type Store struct {
	db      *bbolt.DB
	nowMu   sync.RWMutex
	nowFunc func() time.Time
}

// Open creates parent directories if needed, opens the bbolt database at dbPath,
// and ensures all required buckets exist.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("storage: dbPath is required")
	}
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create db dir %q: %w", dir, err)
	}

	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("storage: open bbolt %q: %w", dbPath, err)
	}

	if err := db.Update(func(tx *bbolt.Tx) error {
		for _, name := range allBuckets {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("create bucket %q: %w", string(name), err)
			}
		}
		return ensureSchedulerIndexesTx(tx)
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: init buckets: %w", err)
	}

	return &Store{db: db, nowFunc: time.Now}, nil
}

// SetNowFunc injects a controllable clock for deterministic testing (P2-05).
// Passing nil resets the store clock to time.Now.
func (s *Store) SetNowFunc(fn func() time.Time) {
	if s == nil {
		return
	}
	if fn == nil {
		fn = time.Now
	}
	s.nowMu.Lock()
	s.nowFunc = fn
	s.nowMu.Unlock()
}

func (s *Store) now() time.Time {
	if s == nil {
		return time.Now().UTC()
	}
	s.nowMu.RLock()
	fn := s.nowFunc
	s.nowMu.RUnlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

// Close closes the underlying bbolt database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetMetaJSON decodes a JSON payload stored under key in bucketMeta.
func (s *Store) GetMetaJSON(key string, dst any) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("storage: store is closed")
	}
	k := strings.TrimSpace(key)
	if k == "" {
		return false, errors.New("storage: meta key is required")
	}
	var raw []byte
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return nil
		}
		v := b.Get([]byte(k))
		if v != nil {
			raw = append([]byte(nil), v...)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if len(raw) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("storage: decode meta %q: %w", k, err)
	}
	return true, nil
}

// SetMetaJSON atomically encodes and stores val under key in bucketMeta.
func (s *Store) SetMetaJSON(key string, val any) error {
	if s == nil || s.db == nil {
		return errors.New("storage: store is closed")
	}
	k := strings.TrimSpace(key)
	if k == "" {
		return errors.New("storage: meta key is required")
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("storage: encode meta %q: %w", k, err)
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return errors.New("storage: meta bucket missing")
		}
		return b.Put([]byte(k), raw)
	})
}

func nextCounter(tx *bbolt.Tx, key []byte) (uint64, error) {
	meta := tx.Bucket(bucketMeta)
	if meta == nil {
		return 0, errors.New("storage: meta bucket missing")
	}
	var current uint64
	if raw := meta.Get(key); len(raw) == 8 {
		current = binary.BigEndian.Uint64(raw)
	} else if len(raw) != 0 {
		return 0, fmt.Errorf("storage: corrupt counter %q length %d", string(key), len(raw))
	}
	next := current + 1
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], next)
	if err := meta.Put(key, buf[:]); err != nil {
		return 0, fmt.Errorf("storage: persist counter %q: %w", string(key), err)
	}
	return next, nil
}

func putJSON(b *bbolt.Bucket, key []byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("storage: marshal %s: %w", string(key), err)
	}
	if err := b.Put(key, data); err != nil {
		return fmt.Errorf("storage: put %s: %w", string(key), err)
	}
	return nil
}

func getJSON[T any](b *bbolt.Bucket, key []byte) (T, bool, error) {
	var zero T
	raw := b.Get(key)
	if raw == nil {
		return zero, false, nil
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, false, fmt.Errorf("storage: unmarshal %s: %w", string(key), err)
	}
	return out, true, nil
}

func loadDreamStateTx(tx *bbolt.Tx) (model.DreamState, error) {
	b := tx.Bucket(bucketDream)
	if b == nil {
		return model.DreamState{}, errors.New("storage: dream bucket missing")
	}
	st, ok, err := getJSON[model.DreamState](b, keyDreamState)
	if err != nil {
		return model.DreamState{}, err
	}
	if !ok {
		return model.DreamState{}, nil
	}
	return st, nil
}

func saveDreamStateTx(tx *bbolt.Tx, st model.DreamState) error {
	b := tx.Bucket(bucketDream)
	if b == nil {
		return errors.New("storage: dream bucket missing")
	}
	return putJSON(b, keyDreamState, st)
}

func bumpCognitionStoreVersionTx(tx *bbolt.Tx) error {
	st, err := loadDreamStateTx(tx)
	if err != nil {
		return err
	}
	st.CognitionStoreVersion++
	return saveDreamStateTx(tx, st)
}

func parsePrefixedSeq(id, prefix string) (uint64, bool) {
	if !strings.HasPrefix(id, prefix) {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(id, prefix), 10, 64)
	return n, err == nil
}

func comparePrefixedID(a, b, prefix string) int {
	na, okA := parsePrefixedSeq(a, prefix)
	nb, okB := parsePrefixedSeq(b, prefix)
	if okA && okB {
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}

// --- Agreements CRUD ---

// AddAgreement persists a new active Agreement linked to sourceMsgID.
func (s *Store) AddAgreement(text, sourceMsgID, sourceQuote string) (model.Agreement, error) {
	if strings.TrimSpace(text) == "" {
		return model.Agreement{}, errors.New("storage: agreement text must not be empty")
	}
	var out model.Agreement
	err := s.db.Update(func(tx *bbolt.Tx) error {
		seq, err := nextCounter(tx, keySeqAgreement)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		out = model.Agreement{
			ID:          fmt.Sprintf("a%d", seq),
			Text:        text,
			SourceMsgID: sourceMsgID,
			SourceQuote: sourceQuote,
			CreatedAt:   now,
			UpdatedAt:   now,
			Active:      true,
		}
		if err := putJSON(tx.Bucket(bucketAgreements), []byte(out.ID), out); err != nil {
			return err
		}
		if _, err := nextCounter(tx, keyAgreementVer); err != nil {
			return err
		}
		return nil
	})
	return out, err
}

// ListAgreements returns stored agreements ordered by creation ID.
// When includeInactive is false, soft-deleted agreements are omitted.
func (s *Store) ListAgreements(includeInactive bool) ([]model.Agreement, error) {
	var out []model.Agreement
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketAgreements)
		return b.ForEach(func(_, v []byte) error {
			var a model.Agreement
			if err := json.Unmarshal(v, &a); err != nil {
				return fmt.Errorf("storage: unmarshal agreement: %w", err)
			}
			if !includeInactive && !a.Active {
				return nil
			}
			out = append(out, a)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "a") < 0
	})
	return out, nil
}

// UpdateAgreement updates the text of an existing Agreement and bumps AgreementVersion.
func (s *Store) UpdateAgreement(id, text string) (model.Agreement, error) {
	if strings.TrimSpace(text) == "" {
		return model.Agreement{}, errors.New("storage: agreement text must not be empty")
	}
	var out model.Agreement
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketAgreements)
		a, ok, err := getJSON[model.Agreement](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		a.Text = text
		a.UpdatedAt = time.Now().UTC()
		if err := putJSON(b, []byte(id), a); err != nil {
			return err
		}
		if _, err := nextCounter(tx, keyAgreementVer); err != nil {
			return err
		}
		out = a
		return nil
	})
	return out, err
}

// RemoveAgreement soft-deletes an Agreement by setting Active=false and bumps AgreementVersion (V2-10).
func (s *Store) RemoveAgreement(id string) (model.Agreement, error) {
	var out model.Agreement
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketAgreements)
		a, ok, err := getJSON[model.Agreement](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if a.Active {
			a.Active = false
			a.UpdatedAt = time.Now().UTC()
			if err := putJSON(b, []byte(id), a); err != nil {
				return err
			}
			if _, err := nextCounter(tx, keyAgreementVer); err != nil {
				return err
			}
		}
		out = a
		return nil
	})
	return out, err
}

// AgreementVersion returns the monotonic version counter incremented whenever an
// agreement is added, updated, or revoked (V2-10, V2-66).
func (s *Store) AgreementVersion() int64 {
	var ver int64
	_ = s.db.View(func(tx *bbolt.Tx) error {
		if raw := tx.Bucket(bucketMeta).Get(keyAgreementVer); len(raw) == 8 {
			ver = int64(binary.BigEndian.Uint64(raw))
		}
		return nil
	})
	return ver
}

// --- Cognitions CRUD + Versioning ---

// AddCognition creates a new Cognition at version 1, records its initial history
// entry, and increments DreamState.CognitionStoreVersion.
func (s *Store) AddCognition(text, reason, source string, pinned bool) (model.Cognition, error) {
	if strings.TrimSpace(text) == "" {
		return model.Cognition{}, errors.New("storage: cognition text must not be empty")
	}
	var out model.Cognition
	err := s.db.Update(func(tx *bbolt.Tx) error {
		seq, err := nextCounter(tx, keySeqCognition)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		out = model.Cognition{
			ID:          fmt.Sprintf("c%d", seq),
			Text:        text,
			Version:     1,
			Pinned:      pinned,
			Active:      true,
			CreatedAt:   now,
			ConfirmedAt: now,
			UpdatedAt:   now,
			History: []model.CognitionVersion{
				{
					Version:   1,
					Text:      text,
					Reason:    reason,
					UpdatedAt: now,
					Source:    source,
				},
			},
		}
		if err := putJSON(tx.Bucket(bucketCognitions), []byte(out.ID), out); err != nil {
			return err
		}
		return bumpCognitionStoreVersionTx(tx)
	})
	return out, err
}

// UpdateCognition updates text and/or pinned state of an existing Cognition,
// increments its Version, appends a CognitionVersion history record, and
// increments DreamState.CognitionStoreVersion.
func (s *Store) UpdateCognition(id, text, reason, source string, pinned *bool) (model.Cognition, error) {
	return s.UpdateCognitionWithVersion(id, nil, text, reason, source, pinned)
}

// UpdateCognitionWithVersion atomically verifies expectedVersion (when non-nil)
// before updating text and/or pinned state, preventing stale edits or dream passes
// from silently overwriting newer cognition revisions (V2-09, Issue #17).
func (s *Store) UpdateCognitionWithVersion(id string, expectedVersion *int, text, reason, source string, pinned *bool) (model.Cognition, error) {
	if strings.TrimSpace(text) == "" && pinned == nil {
		return model.Cognition{}, errors.New("storage: cognition update requires text or pinned")
	}
	var out model.Cognition
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCognitions)
		c, ok, err := getJSON[model.Cognition](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedVersion != nil && c.Version != *expectedVersion {
			return &VersionConflictError{
				Object:          "cognition",
				TargetID:        id,
				ExpectedVersion: int64(*expectedVersion),
				CurrentVersion:  int64(c.Version),
			}
		}
		if strings.TrimSpace(text) != "" {
			c.Text = text
		}
		if pinned != nil {
			c.Pinned = *pinned
		}
		now := s.now().UTC()
		c.Version++
		c.ConfirmedAt = now
		c.UpdatedAt = now
		c.History = append(c.History, model.CognitionVersion{
			Version:   c.Version,
			Text:      c.Text,
			Reason:    reason,
			UpdatedAt: now,
			Source:    source,
		})
		if err := putJSON(b, []byte(id), c); err != nil {
			return err
		}
		if err := bumpCognitionStoreVersionTx(tx); err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

// RemoveCognition soft-deletes a Cognition (Active=false) and increments
// DreamState.CognitionStoreVersion when an active entry is deactivated.
func (s *Store) RemoveCognition(id string) (model.Cognition, error) {
	var out model.Cognition
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCognitions)
		c, ok, err := getJSON[model.Cognition](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if c.Active {
			c.Active = false
			c.UpdatedAt = time.Now().UTC()
			if err := putJSON(b, []byte(id), c); err != nil {
				return err
			}
			if err := bumpCognitionStoreVersionTx(tx); err != nil {
				return err
			}
		}
		out = c
		return nil
	})
	return out, err
}

// GetCognition returns a single Cognition by ID.
func (s *Store) GetCognition(id string) (model.Cognition, bool, error) {
	var out model.Cognition
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		c, ok, err := getJSON[model.Cognition](tx.Bucket(bucketCognitions), []byte(id))
		if err != nil {
			return err
		}
		out = c
		found = ok
		return nil
	})
	return out, found, err
}

// ListCognitions returns cognitions ordered by creation ID.
func (s *Store) ListCognitions(includeInactive bool) ([]model.Cognition, error) {
	var out []model.Cognition
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCognitions)
		return b.ForEach(func(_, v []byte) error {
			var c model.Cognition
			if err := json.Unmarshal(v, &c); err != nil {
				return fmt.Errorf("storage: unmarshal cognition: %w", err)
			}
			if !includeInactive && !c.Active {
				return nil
			}
			out = append(out, c)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "c") < 0
	})
	return out, nil
}

// TopCognitions returns up to limit active cognitions ordered with pinned entries
// first and then by ConfirmedAt descending.
func (s *Store) TopCognitions(limit int) ([]model.Cognition, error) {
	if limit <= 0 {
		return []model.Cognition{}, nil
	}
	active, err := s.ListCognitions(false)
	if err != nil {
		return nil, err
	}
	sort.Slice(active, func(i, j int) bool {
		a, b := active[i], active[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if !a.ConfirmedAt.Equal(b.ConfirmedAt) {
			return a.ConfirmedAt.After(b.ConfirmedAt)
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return comparePrefixedID(a.ID, b.ID, "c") < 0
	})
	if len(active) > limit {
		active = active[:limit]
	}
	return active, nil
}

// --- Dream State & Optimistic Dream Apply ---

// GetDreamState returns the persisted DreamState (or a zero value before the first dream).
func (s *Store) GetDreamState() (model.DreamState, error) {
	var out model.DreamState
	err := s.db.View(func(tx *bbolt.Tx) error {
		st, err := loadDreamStateTx(tx)
		if err != nil {
			return err
		}
		out = st
		return nil
	})
	return out, err
}

// SaveDreamState persists the given DreamState.
func (s *Store) SaveDreamState(state model.DreamState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return saveDreamStateTx(tx, state)
	})
}

// ApplyDreamOps atomically verifies baseVersion against CognitionStoreVersion,
// applies dream operations (protecting Pinned cognitions from update/remove),
// updates DreamState metadata, and increments CognitionStoreVersion if any
// cognition changed.
func (s *Store) ApplyDreamOps(baseVersion int64, res model.DreamResult, lastHistoryMsgID string, now time.Time) (bool, model.DreamState, error) {
	return s.applyDreamOpsAtomic(baseVersion, res, nil, lastHistoryMsgID, now)
}

func (s *Store) applyDreamOpsAtomic(
	baseVersion int64,
	res model.DreamResult,
	dreamedSegIDs []string,
	lastHistoryMsgID string,
	now time.Time,
) (bool, model.DreamState, error) {
	var changed bool
	var outState model.DreamState

	nowUTC := now.UTC()
	if now.IsZero() {
		nowUTC = time.Now().UTC()
	}

	err := s.db.Update(func(tx *bbolt.Tx) error {
		state, err := loadDreamStateTx(tx)
		if err != nil {
			return err
		}
		if state.CognitionStoreVersion != baseVersion {
			outState = state
			return ErrVersionConflict
		}

		cogBucket := tx.Bucket(bucketCognitions)
		for _, op := range res.Ops {
			kind := strings.ToLower(strings.TrimSpace(op.Op))
			switch kind {
			case "confirm":
				c, ok, err := getJSON[model.Cognition](cogBucket, []byte(op.ID))
				if err != nil {
					return err
				}
				if !ok || !c.Active {
					continue
				}
				c.ConfirmedAt = nowUTC
				if err := putJSON(cogBucket, []byte(c.ID), c); err != nil {
					return err
				}
				changed = true

			case "update":
				if strings.TrimSpace(op.Text) == "" {
					continue
				}
				c, ok, err := getJSON[model.Cognition](cogBucket, []byte(op.ID))
				if err != nil {
					return err
				}
				if !ok || !c.Active || c.Pinned {
					continue
				}
				c.Version++
				c.Text = op.Text
				c.ConfirmedAt = nowUTC
				c.UpdatedAt = nowUTC
				c.History = append(c.History, model.CognitionVersion{
					Version:   c.Version,
					Text:      op.Text,
					Reason:    op.Reason,
					UpdatedAt: nowUTC,
					Source:    "dream",
				})
				if err := putJSON(cogBucket, []byte(c.ID), c); err != nil {
					return err
				}
				changed = true

			case "add":
				if strings.TrimSpace(op.Text) == "" {
					continue
				}
				seq, err := nextCounter(tx, keySeqCognition)
				if err != nil {
					return err
				}
				c := model.Cognition{
					ID:          fmt.Sprintf("c%d", seq),
					Text:        op.Text,
					Version:     1,
					Pinned:      false,
					Active:      true,
					CreatedAt:   nowUTC,
					ConfirmedAt: nowUTC,
					UpdatedAt:   nowUTC,
					History: []model.CognitionVersion{
						{
							Version:   1,
							Text:      op.Text,
							Reason:    op.Reason,
							UpdatedAt: nowUTC,
							Source:    "dream",
						},
					},
				}
				if err := putJSON(cogBucket, []byte(c.ID), c); err != nil {
					return err
				}
				changed = true

			case "remove":
				c, ok, err := getJSON[model.Cognition](cogBucket, []byte(op.ID))
				if err != nil {
					return err
				}
				if !ok || !c.Active || c.Pinned {
					continue
				}
				c.Active = false
				c.UpdatedAt = nowUTC
				if err := putJSON(cogBucket, []byte(c.ID), c); err != nil {
					return err
				}
				changed = true
			}
		}

		state.LastDreamAt = nowUTC
		if lastHistoryMsgID != "" {
			state.LastDreamHistoryMsgID = lastHistoryMsgID
		}
		for _, segID := range dreamedSegIDs {
			segID = strings.TrimSpace(segID)
			if segID == "" {
				continue
			}
			exists := false
			for _, existing := range state.DreamedSegmentIDs {
				if existing == segID {
					exists = true
					break
				}
			}
			if !exists {
				state.DreamedSegmentIDs = append(state.DreamedSegmentIDs, segID)
			}
		}
		state.PendingAgreementNotes = strings.TrimSpace(res.AgreementNotes)
		if changed {
			state.CognitionStoreVersion++
		}
		if err := saveDreamStateTx(tx, state); err != nil {
			return err
		}
		outState = state
		return nil
	})
	return changed, outState, err
}

// --- Reminders CRUD ---

// AddReminder creates a new active Reminder with default timezone/missed policy.
func (s *Store) AddReminder(text string, fireAt time.Time, cronExpr string) (model.Reminder, error) {
	return s.AddReminderWithOptions(model.Reminder{
		Text:     text,
		FireAt:   fireAt,
		CronExpr: cronExpr,
	})
}

// AddReminderWithOptions creates a new active Reminder preserving optional
// Timezone, MissedPolicy, and NeedsInference settings (P2-05).
func (s *Store) AddReminderWithOptions(r model.Reminder) (model.Reminder, error) {
	phrase, replyErr := model.NormalizeReplyCondition(r.UnlessReply, r.CronExpr)
	if replyErr != nil {
		return model.Reminder{}, replyErr
	}
	if strings.TrimSpace(r.Text) == "" {
		return model.Reminder{}, errors.New("storage: reminder text must not be empty")
	}
	policy, ok := model.NormalizeReminderMissedPolicy(r.MissedPolicy)
	if !ok {
		return model.Reminder{}, fmt.Errorf("storage: invalid reminder missed_policy %q", r.MissedPolicy)
	}
	var out model.Reminder
	err := s.db.Update(func(tx *bbolt.Tx) error {
		seq, err := nextCounter(tx, keySeqReminder)
		if err != nil {
			return err
		}
		now := s.now()
		var normalizedFireAt time.Time
		if !r.FireAt.IsZero() {
			normalizedFireAt = r.FireAt.UTC()
		}
		out = model.Reminder{
			ID:             fmt.Sprintf("r%d", seq),
			Text:           r.Text,
			FireAt:         normalizedFireAt,
			CronExpr:       strings.TrimSpace(r.CronExpr),
			Timezone:       strings.TrimSpace(r.Timezone),
			MissedPolicy:   policy,
			NeedsInference: r.NeedsInference,
			UnlessReply:    phrase,
			Status:         model.ReminderActive,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		return putReminderTx(tx, out)
	})
	return out, err
}

// ListReminders lists reminders ordered by creation ID.
// By default (includeAll=false), only active and paused reminders are returned.
func (s *Store) ListReminders(includeAll bool) ([]model.Reminder, error) {
	var out []model.Reminder
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminders)
		return b.ForEach(func(_, v []byte) error {
			var r model.Reminder
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reminder: %w", err)
			}
			if !includeAll && r.Status != model.ReminderActive && r.Status != model.ReminderPaused {
				return nil
			}
			out = append(out, r)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "r") < 0
	})
	return out, nil
}

// GetReminder retrieves a single Reminder by ID.
func (s *Store) GetReminder(id string) (model.Reminder, bool, error) {
	var out model.Reminder
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		r, ok, err := getJSON[model.Reminder](tx.Bucket(bucketReminders), []byte(id))
		if err != nil {
			return err
		}
		out = r
		found = ok
		return nil
	})
	return out, found, err
}

// UpdateReminder persists updated fields for an existing Reminder and returns the stored copy.
func (s *Store) UpdateReminder(r model.Reminder) (model.Reminder, error) {
	if strings.TrimSpace(r.ID) == "" {
		return model.Reminder{}, errors.New("storage: reminder ID must not be empty")
	}
	var out model.Reminder
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminders)
		if b.Get([]byte(r.ID)) == nil {
			return ErrNotFound
		}
		if !r.FireAt.IsZero() {
			r.FireAt = r.FireAt.UTC()
		}
		if !r.LastFiredAt.IsZero() {
			r.LastFiredAt = r.LastFiredAt.UTC()
		}
		r.UpdatedAt = s.now()
		if err := putReminderTx(tx, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

// SetReminderStatus transitions a Reminder's status.
func (s *Store) SetReminderStatus(id string, st model.ReminderStatus) (model.Reminder, error) {
	switch st {
	case model.ReminderActive, model.ReminderPaused, model.ReminderFired, model.ReminderCancelled:
	default:
		return model.Reminder{}, fmt.Errorf("storage: invalid reminder status %q", st)
	}
	var out model.Reminder
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminders)
		r, ok, err := getJSON[model.Reminder](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if r.Status == model.ReminderSatisfied && st != model.ReminderCancelled {
			return ErrReminderSettled
		}
		r.Status = st
		r.UpdatedAt = s.now()
		if err := putReminderTx(tx, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

// DueReminders returns all active reminders whose FireAt is at or before now,
// sorted earliest FireAt first.
func (s *Store) DueReminders(now time.Time) ([]model.Reminder, error) {
	cutoff := encodeTimeKey(now.UTC())
	var out []model.Reminder
	err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxRemindersDue)
		rb := tx.Bucket(bucketReminders)
		if idx == nil || rb == nil {
			return nil
		}
		c := idx.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if len(k) < timeKeyLen {
				continue
			}
			if bytes.Compare(k[:timeKeyLen], cutoff[:]) > 0 {
				break
			}
			v := rb.Get(k[timeKeyLen:])
			if v == nil {
				continue
			}
			var r model.Reminder
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reminder: %w", err)
			}
			if r.Status != model.ReminderActive || r.FireAt.IsZero() || r.FireAt.After(now) {
				continue
			}
			out = append(out, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].FireAt.Equal(out[j].FireAt) {
			return out[i].FireAt.Before(out[j].FireAt)
		}
		return comparePrefixedID(out[i].ID, out[j].ID, "r") < 0
	})
	return out, nil
}

// --- Persistent Main Queue (D20) ---

func queueKey(seq uint64) []byte {
	return []byte(fmt.Sprintf("%020d", seq))
}

// ParseQueueSeq extracts the numeric sequence from a QueueItem.ID.
func ParseQueueSeq(id string) (uint64, error) {
	seq, err := strconv.ParseUint(strings.TrimSpace(id), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("storage: invalid queue item id %q: %w", id, err)
	}
	return seq, nil
}

func encodeQueuePayload(payload any) (string, error) {
	if payload == nil {
		return "", nil
	}
	switch v := payload.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("storage: marshal queue payload: %w", err)
		}
		return string(b), nil
	}
}

func defaultWakeupRole(kind model.QueueItemKind) model.WakeupRole {
	if kind == model.QueueMasterMessage {
		return model.WakeupRoleMaster
	}
	return model.WakeupRoleNonHuman
}

// Enqueue appends a new QueuePending work item to the persistent FIFO queue.
func (s *Store) Enqueue(kind model.QueueItemKind, payload any) (model.QueueItem, error) {
	return s.EnqueueWithMeta(kind, payload, "", defaultWakeupRole(kind), "", 0)
}

// GetCommandDedup returns the previously recorded result ID (e.g. msg_id) for
// a client command ID if it was already processed.
func (s *Store) GetCommandDedup(cmdID string) (string, bool, error) {
	cmdID = strings.TrimSpace(cmdID)
	if cmdID == "" {
		return "", false, nil
	}
	var out string
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bucketMeta).Get([]byte("dedup:cmd:" + cmdID))
		if len(raw) > 0 {
			out = string(raw)
			found = true
		}
		return nil
	})
	return out, found, err
}

// RecordCommandDedup durably records a processed client command ID -> result ID mapping.
func (s *Store) RecordCommandDedup(cmdID, resultID string) error {
	cmdID = strings.TrimSpace(cmdID)
	resultID = strings.TrimSpace(resultID)
	if cmdID == "" || resultID == "" {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketMeta).Put([]byte("dedup:cmd:"+cmdID), []byte(resultID))
	})
}

// EnqueueWithMeta appends a new QueuePending work item with explicit correlation,
// wakeup role, segment ID, and driver epoch metadata. For QueueMasterMessage with
// a non-empty refID, duplicate enqueues return the existing item idempotently.
func (s *Store) EnqueueWithMeta(kind model.QueueItemKind, payload any, refID string, role model.WakeupRole, segmentID string, epoch uint64) (model.QueueItem, error) {
	return s.enqueueWithMeta(kind, payload, refID, role, segmentID, epoch, "", nil)
}

func (s *Store) enqueueWithMeta(kind model.QueueItemKind, payload any, refID string, role model.WakeupRole, segmentID string, epoch uint64, branch string, accepted func(*bbolt.Tx) error) (model.QueueItem, error) {
	payloadStr, err := encodeQueuePayload(payload)
	if err != nil {
		return model.QueueItem{}, err
	}
	if role == "" {
		role = defaultWakeupRole(kind)
	}
	refID = strings.TrimSpace(refID)
	var out model.QueueItem
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bq := tx.Bucket(bucketQueue)
		if kind == model.QueueMasterMessage && refID != "" {
			var existing model.QueueItem
			var dup bool
			if err := bq.ForEach(func(_, v []byte) error {
				if dup {
					return nil
				}
				var item model.QueueItem
				if err := json.Unmarshal(v, &item); err != nil {
					return err
				}
				if item.Kind == model.QueueMasterMessage && item.RefID == refID {
					existing = item
					dup = true
				}
				return nil
			}); err != nil {
				return err
			}
			if dup {
				out = existing
				return nil
			}
		}

		seq, err := nextCounter(tx, keySeqQueue)
		if err != nil {
			return err
		}
		key := queueKey(seq)
		now := time.Now().UTC()
		out = model.QueueItem{
			BranchRef:    branch,
			ID:           string(key),
			Kind:         kind,
			Status:       model.QueuePending,
			Payload:      payloadStr,
			RefID:        refID,
			WakeupRole:   role,
			SegmentID:    strings.TrimSpace(segmentID),
			AttemptEpoch: epoch,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if accepted != nil {
			if err := accepted(tx); err != nil {
				return err
			}
		}
		return putJSON(bq, key, out)
	})
	return out, err
}

// GetQueueItem retrieves a single queue item by numeric sequence ID.
func (s *Store) GetQueueItem(seq uint64) (model.QueueItem, bool, error) {
	var out model.QueueItem
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		item, ok, err := getJSON[model.QueueItem](tx.Bucket(bucketQueue), queueKey(seq))
		if err != nil {
			return err
		}
		out = item
		found = ok
		return nil
	})
	return out, found, err
}

// ListQueueItems returns all persisted queue items in FIFO sequence order.
func (s *Store) ListQueueItems() ([]model.QueueItem, error) {
	out := make([]model.QueueItem, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		return b.ForEach(func(k, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			out = append(out, item)
			return nil
		})
	})
	return out, err
}

// RecoveryReport summarizes the outcome of a 4-state startup recovery pass.
type RecoveryReport struct {
	Resumed    int
	Confirmed  int
	Cancelled  int
	Unverified int
}

const intentReasonInterruptedNoReply = "interrupted_no_reply_evidence"

// RecoverProcessing resets any QueueProcessing items back to QueuePending after
// an unclean shutdown so they can be re-claimed on restart.
func (s *Store) RecoverProcessing() (int, error) {
	rep, err := s.RecoverProcessingWithEvidence(nil)
	return rep.Resumed, err
}

// RecoverProcessingWithEvidence reconciles stranded QueueProcessing items and
// durable write intents after an unclean shutdown (V2-12):
//   - Cancelled items and intents stay cancelled (never resurrect).
//   - Confirmed intents or items whose evidence already landed finalize as QueueDone.
//   - Unissued / interrupted items without evidence reset to QueuePending in FIFO order.
//   - Dispatched-without-evidence external write intents remain dispatched_unverified
//     so subsequent duplicate writes to the same target are blocked.
func (s *Store) RecoverProcessingWithEvidence(hasEvidence func(item model.QueueItem) (bool, string)) (RecoveryReport, error) {
	var rep RecoveryReport
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bq := tx.Bucket(bucketQueue)
		bi := tx.Bucket(bucketIntents)
		now := time.Now().UTC()

		// Collect all intents per OpID so key ordering never shadows a confirmed
		// or cancelled attempt behind another attempt (e.g. epoch-10 vs epoch-2).
		intentsByOp := make(map[string][]model.WriteIntentRecord)
		if bi != nil {
			if err := bi.ForEach(func(k, v []byte) error {
				var rec model.WriteIntentRecord
				if err := json.Unmarshal(v, &rec); err != nil {
					return fmt.Errorf("storage: unmarshal write intent %q: %w", string(k), err)
				}
				if rec.OpID != "" {
					intentsByOp[rec.OpID] = append(intentsByOp[rec.OpID], rec)
				}
				return nil
			}); err != nil {
				return err
			}
		}

		c := bq.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if item.Status == model.QueueCancelled {
				rep.Cancelled++
				continue
			}
			if item.Status != model.QueueProcessing {
				continue
			}

			opID := ""
			if item.Kind == model.QueueMasterMessage && item.RefID != "" {
				opID = "turn:" + item.RefID
			}
			recs := intentsByOp[opID]

			// Precedence 1: any confirmed intent finalizes the queue item as QueueDone.
			var confirmedIntent *model.WriteIntentRecord
			for i := range recs {
				if recs[i].Status == model.WorkIntentConfirmed {
					confirmedIntent = &recs[i]
					break
				}
			}
			if confirmedIntent != nil {
				item.Status = model.QueueDone
				item.LastError = ""
				item.UpdatedAt = now
				if err := putJSON(bq, k, item); err != nil {
					return err
				}
				if bi != nil {
					for i := range recs {
						if recs[i].Status == model.WorkIntentPendingDispatch || recs[i].Status == model.WorkIntentDispatchedUnverified {
							recs[i].Status = model.WorkIntentConfirmed
							if recs[i].Evidence == "" {
								recs[i].Evidence = confirmedIntent.Evidence
							}
							recs[i].UpdatedAt = now
							if err := putJSON(bi, []byte(recs[i].Key), recs[i]); err != nil {
								return err
							}
						}
					}
					intentsByOp[opID] = recs
				}
				rep.Confirmed++
				continue
			}

			// Precedence 2: external evidence callback (e.g. Dot reply already in HistoryLog).
			if hasEvidence != nil {
				if confirmed, ev := hasEvidence(item); confirmed {
					item.Status = model.QueueDone
					item.LastError = ""
					item.UpdatedAt = now
					if err := putJSON(bq, k, item); err != nil {
						return err
					}
					if bi != nil && len(recs) > 0 {
						for i := range recs {
							if recs[i].Status == model.WorkIntentPendingDispatch || recs[i].Status == model.WorkIntentDispatchedUnverified {
								recs[i].Status = model.WorkIntentConfirmed
								recs[i].Evidence = ev
								recs[i].UpdatedAt = now
								if err := putJSON(bi, []byte(recs[i].Key), recs[i]); err != nil {
									return err
								}
							}
						}
						intentsByOp[opID] = recs
					}
					rep.Confirmed++
					continue
				}
			}

			// Precedence 3: explicit cancellation intent (not merely a prior crash-retry supersession).
			hasExplicitCancel := false
			hasActiveIntent := false
			for i := range recs {
				switch recs[i].Status {
				case model.WorkIntentPendingDispatch, model.WorkIntentDispatchedUnverified:
					hasActiveIntent = true
				case model.WorkIntentCancelled:
					if recs[i].Evidence != intentReasonInterruptedNoReply {
						hasExplicitCancel = true
					}
				}
			}
			if hasExplicitCancel && !hasActiveIntent {
				item.Status = model.QueueCancelled
				item.UpdatedAt = now
				if err := putJSON(bq, k, item); err != nil {
					return err
				}
				rep.Cancelled++
				continue
			}

			// Precedence 4: no reply evidence — resume queue item in FIFO order.
			// When hasEvidence actively verified no local Dot reply landed, supersede
			// prior unconfirmed turn_reply intents so the resumed attempt can record a
			// fresh turn_reply intent cleanly (never touching external write intents).
			if hasEvidence != nil && bi != nil && len(recs) > 0 {
				for i := range recs {
					if recs[i].Action == "turn_reply" &&
						(recs[i].Status == model.WorkIntentPendingDispatch || recs[i].Status == model.WorkIntentDispatchedUnverified) {
						recs[i].Status = model.WorkIntentCancelled
						recs[i].Evidence = intentReasonInterruptedNoReply
						recs[i].UpdatedAt = now
						if err := putJSON(bi, []byte(recs[i].Key), recs[i]); err != nil {
							return err
						}
					}
				}
				intentsByOp[opID] = recs
			}

			item.Status = model.QueuePending
			item.UpdatedAt = now
			if err := putJSON(bq, k, item); err != nil {
				return err
			}
			rep.Resumed++
		}

		if bi != nil {
			if err := bi.ForEach(func(_, v []byte) error {
				var rec model.WriteIntentRecord
				if err := json.Unmarshal(v, &rec); err != nil {
					return err
				}
				if rec.Status == model.WorkIntentDispatchedUnverified {
					rep.Unverified++
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return rep, err
}

// ClaimNext atomically claims the oldest QueuePending item in FIFO order,
// transitioning it to QueueProcessing and incrementing Attempts.
func (s *Store) ClaimNext() (model.QueueItem, bool, error) {
	return s.ClaimNextMatching(nil)
}

// ClaimNextMatching atomically claims the oldest QueuePending item matching
// predicate (or any QueuePending item if match is nil).
func (s *Store) ClaimNextMatching(match func(model.QueueItem) bool) (model.QueueItem, bool, error) {
	return s.claimNextPending(match, false)
}

// ClaimBranchTurn leaves a branch parked until its earlier driver wait is
// resolved. A different project's model may still be available.
func (s *Store) ClaimBranchTurn(match func(model.QueueItem) bool) (model.QueueItem, bool, error) {
	return s.claimNextPending(match, true)
}

func (s *Store) claimNextPending(match func(model.QueueItem) bool, branchFIFO bool) (model.QueueItem, bool, error) {
	blocked := make(map[string]bool)
	var out model.QueueItem
	var claimed bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if branchFIFO && item.Status == model.QueueWaitingDriver && item.Kind == model.QueueMasterMessage {
				blocked[item.BranchRef] = true
			}
			if branchFIFO && blocked[item.BranchRef] {
				continue
			}
			if item.Status != model.QueuePending {
				continue
			}
			if match != nil && !match(item) {
				continue
			}
			item.Status = model.QueueProcessing
			item.Attempts++
			item.UpdatedAt = time.Now().UTC()
			if err := putJSON(b, k, item); err != nil {
				return err
			}
			out = item
			claimed = true
			return nil
		}
		return nil
	})
	return out, claimed, err
}

// ClaimNextInferenceStrictFIFO claims the oldest matching QueuePending item, or
// if an older matching QueueWaitingDriver item sits ahead of a QueuePending item,
// re-claims that oldest QueueWaitingDriver item first so newer messages can never
// overtake parked messages in FIFO conversation order (V2-36). If no matching
// QueuePending item exists, parked items remain parked until explicitly resumed.
func (s *Store) ClaimNextInferenceStrictFIFO(match func(model.QueueItem) bool) (model.QueueItem, bool, error) {
	var out model.QueueItem
	var claimed bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		c := b.Cursor()

		var firstWaitingKey []byte
		var firstWaiting model.QueueItem
		hasWaiting := false

		var firstPendingKey []byte
		var firstPending model.QueueItem
		hasPending := false

		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if match != nil && !match(item) {
				continue
			}
			if !hasWaiting && item.Status == model.QueueWaitingDriver {
				firstWaitingKey = append([]byte(nil), k...)
				firstWaiting = item
				hasWaiting = true
			}
			if !hasPending && item.Status == model.QueuePending {
				firstPendingKey = append([]byte(nil), k...)
				firstPending = item
				hasPending = true
				break
			}
		}

		if !hasPending {
			return nil
		}

		targetKey := firstPendingKey
		target := firstPending
		if hasWaiting && string(firstWaitingKey) < string(firstPendingKey) {
			targetKey = firstWaitingKey
			target = firstWaiting
		}

		target.Status = model.QueueProcessing
		target.LastError = ""
		target.Attempts++
		target.UpdatedAt = time.Now().UTC()
		if err := putJSON(b, targetKey, target); err != nil {
			return err
		}
		out = target
		claimed = true
		return nil
	})
	return out, claimed, err
}

// ParkPendingMatching transitions all QueuePending items matching predicate into
// QueueWaitingDriver so queued items behind a failed driver probe park cleanly in
// FIFO order without spinning.
func (s *Store) ParkPendingMatching(match func(model.QueueItem) bool, reason string) (int, error) {
	var parked int
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		c := b.Cursor()
		now := time.Now().UTC()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if item.Status != model.QueuePending {
				continue
			}
			if match != nil && !match(item) {
				continue
			}
			item.Status = model.QueueWaitingDriver
			item.LastError = reason
			item.UpdatedAt = now
			if err := putJSON(b, k, item); err != nil {
				return err
			}
			parked++
		}
		return nil
	})
	return parked, err
}

// ParkQueueItem moves an active queue item into QueueWaitingDriver so it can
// resume in original FIFO order once an ACP driver becomes available (V2-36).
func (s *Store) ParkQueueItem(seq uint64, reason string) error {
	key := queueKey(seq)
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		item, ok, err := getJSON[model.QueueItem](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if item.Status == model.QueueCancelled || item.Status == model.QueueDone {
			return nil
		}
		item.Status = model.QueueWaitingDriver
		item.LastError = reason
		item.UpdatedAt = time.Now().UTC()
		return putJSON(b, key, item)
	})
}

// ResumeWaitingQueueItems transitions all QueueWaitingDriver items back to
// QueuePending in FIFO order without ever resurrecting QueueCancelled items.
func (s *Store) ResumeWaitingQueueItems() (int, error) {
	return s.ResumeWaitingMatching(nil)
}

func (s *Store) ResumeWaitingMatching(match func(model.QueueItem) bool) (int, error) {
	return s.resumeWaiting(func(_ *bbolt.Tx, item model.QueueItem) (bool, error) { return match == nil || match(item), nil })
}

// Resume only the branches that use the recovered harness. Check the segment
// binding in the same transaction as the status change.
func (s *Store) ResumeBranchDriver(harness string, fallback model.HarnessKind) (int, error) {
	return s.resumeWaiting(func(tx *bbolt.Tx, item model.QueueItem) (bool, error) {
		if item.Kind != model.QueueMasterMessage || model.NormalizeBranchRef(item.BranchRef) == "main" {
			return false, nil
		}
		node, ok, err := getJSON[model.SegmentNode](tx.Bucket(bucketSegments), []byte(item.SegmentID))
		if err != nil || !ok {
			return false, err
		}
		kind := node.Harness
		if kind == "" {
			kind = fallback
		}
		return model.NormalizeHarnessID(string(kind)) == harness, nil
	})
}

func (s *Store) resumeWaiting(eligible func(*bbolt.Tx, model.QueueItem) (bool, error)) (int, error) {
	var resumed int
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		c := b.Cursor()
		now := time.Now().UTC()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if item.Status != model.QueueWaitingDriver {
				continue
			}
			matched, err := eligible(tx, item)
			if err != nil {
				return err
			}
			if !matched {
				continue
			}
			item.Status = model.QueuePending
			item.LastError = ""
			item.UpdatedAt = now
			if err := putJSON(b, k, item); err != nil {
				return err
			}
			resumed++
		}
		return nil
	})
	return resumed, err
}

// CancelQueueItem marks a specific queue item as QueueCancelled.
func (s *Store) CancelQueueItem(seq uint64, reason string) error {
	key := queueKey(seq)
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		item, ok, err := getJSON[model.QueueItem](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if item.Status == model.QueueDone {
			return nil
		}
		item.Status = model.QueueCancelled
		item.LastError = reason
		item.UpdatedAt = time.Now().UTC()
		return putJSON(b, key, item)
	})
}

// CancelQueueItemByRef marks all non-done queue items matching refID as
// QueueCancelled and cancels any pending turn_reply write intent for that refID
// without cancelling unrelated external write intents (V2-12, V2-36).
func (s *Store) CancelQueueItemByRef(refID, reason string) (int, error) {
	cancelled, _, err := s.cancelQueueItemByRef(refID, reason, false)
	return cancelled, err
}

func (s *Store) WithdrawOwnerMessage(refID string) (int, []model.Reminder, error) {
	return s.cancelQueueItemByRef(refID, "withdrawn_by_master", true)
}

func (s *Store) cancelQueueItemByRef(refID, reason string, withdraw bool) (int, []model.Reminder, error) {
	var changed []model.Reminder
	refID = strings.TrimSpace(refID)
	if refID == "" {
		return 0, nil, nil
	}
	var cancelled int
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bq := tx.Bucket(bucketQueue)
		bi := tx.Bucket(bucketIntents)
		now := time.Now().UTC()

		c := bq.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
			}
			if item.RefID != refID {
				continue
			}
			if item.Status == model.QueueDone || item.Status == model.QueueCancelled {
				continue
			}
			item.Status = model.QueueCancelled
			item.LastError = reason
			item.UpdatedAt = now
			if err := putJSON(bq, k, item); err != nil {
				return err
			}
			cancelled++
		}

		if bi != nil {
			ic := bi.Cursor()
			for k, v := ic.First(); k != nil; k, v = ic.Next() {
				var rec model.WriteIntentRecord
				if err := json.Unmarshal(v, &rec); err != nil {
					continue
				}
				if rec.Action != "turn_reply" || rec.OpID != "turn:"+refID {
					continue
				}
				if rec.Status == model.WorkIntentConfirmed || rec.Status == model.WorkIntentCancelled {
					continue
				}
				rec.Status = model.WorkIntentCancelled
				rec.Evidence = reason
				rec.UpdatedAt = now
				if err := putJSON(bi, k, rec); err != nil {
					return err
				}
			}
		}
		if withdraw && cancelled > 0 {
			var err error
			changed, err = s.withdrawReply(tx, refID)
			return err
		}
		return nil
	})
	return cancelled, changed, err
}

// RequeueItem resets a QueueProcessing item back to QueuePending (e.g. when a
// harness switch occurred before prompt dispatch) unless it was already done or cancelled.
func (s *Store) RequeueItem(seq uint64) error {
	key := queueKey(seq)
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		item, ok, err := getJSON[model.QueueItem](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if item.Status == model.QueueCancelled || item.Status == model.QueueDone {
			return nil
		}
		item.Status = model.QueuePending
		item.LastError = ""
		item.UpdatedAt = time.Now().UTC()
		return putJSON(b, key, item)
	})
}

// QueueStatusByRef returns the latest queue item status matching refID.
func (s *Store) QueueStatusByRef(refID string) (model.QueueItemStatus, bool, error) {
	refID = strings.TrimSpace(refID)
	if refID == "" {
		return "", false, nil
	}
	var status model.QueueItemStatus
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		return b.ForEach(func(_, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if item.RefID == refID {
				status = item.Status
				found = true
			}
			return nil
		})
	})
	return status, found, err
}

// MarkQueueDone marks a queue item as QueueDone unless it was already cancelled.
func (s *Store) MarkQueueDone(seq uint64) error {
	key := queueKey(seq)
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		item, ok, err := getJSON[model.QueueItem](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if item.Status == model.QueueCancelled {
			return nil
		}
		item.Status = model.QueueDone
		item.LastError = ""
		item.UpdatedAt = time.Now().UTC()
		return putJSON(b, key, item)
	})
}

// MarkQueueFailed marks a queue item as QueueFailed with errMsg recorded unless already cancelled.
func (s *Store) MarkQueueFailed(seq uint64, errMsg string) error {
	key := queueKey(seq)
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		item, ok, err := getJSON[model.QueueItem](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if item.Status == model.QueueCancelled {
			return nil
		}
		item.Status = model.QueueFailed
		item.LastError = errMsg
		item.UpdatedAt = time.Now().UTC()
		return putJSON(b, key, item)
	})
}

// PendingQueueCount returns the number of items currently in QueuePending state.
func (s *Store) PendingQueueCount() (int, error) {
	var count int
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		return b.ForEach(func(_, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item: %w", err)
			}
			if item.Status == model.QueuePending {
				count++
			}
			return nil
		})
	})
	return count, err
}

// CancelledRefIDs returns the set of RefIDs whose queue items were withdrawn or
// explicitly cancelled (excluding stale_driver_epoch interruptions) so wakeup
// context never resurrects withdrawn master messages.
func (s *Store) CancelledRefIDs() (map[string]struct{}, error) {
	out := make(map[string]struct{})
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		return b.ForEach(func(_, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if item.Status == model.QueueCancelled && item.RefID != "" && item.LastError != "stale_driver_epoch" {
				out[item.RefID] = struct{}{}
			}
			return nil
		})
	})
	return out, err
}

// WaitingQueueCount returns the number of items parked in QueueWaitingDriver state.
func (s *Store) WaitingQueueCount() (int, error) {
	var count int
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		return b.ForEach(func(_, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("storage: unmarshal queue item: %w", err)
			}
			if item.Status == model.QueueWaitingDriver {
				count++
			}
			return nil
		})
	})
	return count, err
}

// --- 4-State Write Intent & Evidence Ledger (V2-12) ---

// WriteIntentKey returns the deterministic composite storage key for a write intent.
func WriteIntentKey(segmentID, attemptID, opID string) string {
	seg := strings.TrimSpace(segmentID)
	att := strings.TrimSpace(attemptID)
	op := strings.TrimSpace(opID)
	return seg + "|" + att + "|" + op
}

// BeginWriteIntent persists a write intent before execution. If the same key or
// an earlier intent for the same (Action, TargetID) is still pending_dispatch or
// dispatched_unverified, it returns ErrUnverifiedIntentExists to block duplicate
// writes (V2-12). Existing confirmed or cancelled keys are never overwritten.
func (s *Store) BeginWriteIntent(rec model.WriteIntentRecord) (model.WriteIntentRecord, error) {
	rec.OpID = strings.TrimSpace(rec.OpID)
	rec.Action = strings.TrimSpace(rec.Action)
	rec.TargetID = strings.TrimSpace(rec.TargetID)
	rec.SegmentID = strings.TrimSpace(rec.SegmentID)
	rec.AttemptID = strings.TrimSpace(rec.AttemptID)
	if rec.OpID == "" {
		return model.WriteIntentRecord{}, errors.New("storage: write intent op_id is required")
	}
	if rec.Action == "" {
		return model.WriteIntentRecord{}, errors.New("storage: write intent action is required")
	}
	if rec.Key == "" {
		rec.Key = WriteIntentKey(rec.SegmentID, rec.AttemptID, rec.OpID)
	}
	if rec.Status == "" {
		rec.Status = model.WorkIntentPendingDispatch
	}

	var out model.WriteIntentRecord
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)

		now := time.Now().UTC()
		existing, ok, err := getJSON[model.WriteIntentRecord](b, []byte(rec.Key))
		if err != nil {
			return err
		}
		if ok {
			switch existing.Status {
			case model.WorkIntentDispatchedUnverified:
				return ErrUnverifiedIntentExists
			case model.WorkIntentConfirmed:
				return ErrIntentAlreadyConfirmed
			case model.WorkIntentCancelled:
				return ErrIntentCancelled
			default:
				rec.CreatedAt = existing.CreatedAt
			}
		} else {
			rec.CreatedAt = now
		}

		if rec.TargetID != "" {
			var conflict bool
			if err := b.ForEach(func(_, v []byte) error {
				var other model.WriteIntentRecord
				if err := json.Unmarshal(v, &other); err != nil {
					return err
				}
				if other.Key != rec.Key &&
					other.Action == rec.Action &&
					other.TargetID == rec.TargetID &&
					(other.Status == model.WorkIntentDispatchedUnverified || other.Status == model.WorkIntentPendingDispatch) {
					conflict = true
				}
				return nil
			}); err != nil {
				return err
			}
			if conflict {
				return ErrUnverifiedIntentExists
			}
		}

		rec.UpdatedAt = now
		if err := putJSON(b, []byte(rec.Key), rec); err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// MarkWriteIntentDispatched transitions a pending intent to dispatched_unverified.
func (s *Store) MarkWriteIntentDispatched(key string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		rec, ok, err := getJSON[model.WriteIntentRecord](b, []byte(key))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status == model.WorkIntentConfirmed || rec.Status == model.WorkIntentCancelled {
			return nil
		}
		rec.Status = model.WorkIntentDispatchedUnverified
		rec.UpdatedAt = time.Now().UTC()
		return putJSON(b, []byte(key), rec)
	})
}

// ConfirmWriteIntent records verification evidence and marks an intent confirmed.
func (s *Store) ConfirmWriteIntent(key, evidence string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		rec, ok, err := getJSON[model.WriteIntentRecord](b, []byte(key))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		rec.Status = model.WorkIntentConfirmed
		rec.Evidence = strings.TrimSpace(evidence)
		rec.UpdatedAt = time.Now().UTC()
		return putJSON(b, []byte(key), rec)
	})
}

// CancelWriteIntent marks an unconfirmed intent as cancelled with reason recorded.
func (s *Store) CancelWriteIntent(key, reason string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		rec, ok, err := getJSON[model.WriteIntentRecord](b, []byte(key))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status == model.WorkIntentConfirmed {
			return nil
		}
		rec.Status = model.WorkIntentCancelled
		rec.Evidence = strings.TrimSpace(reason)
		rec.UpdatedAt = time.Now().UTC()
		return putJSON(b, []byte(key), rec)
	})
}

// GetWriteIntent retrieves a write intent by composite key.
func (s *Store) GetWriteIntent(key string) (model.WriteIntentRecord, bool, error) {
	var out model.WriteIntentRecord
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		rec, ok, err := getJSON[model.WriteIntentRecord](tx.Bucket(bucketIntents), []byte(key))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListWriteIntents returns all persisted write intents sorted by CreatedAt.
func (s *Store) ListWriteIntents() ([]model.WriteIntentRecord, error) {
	out := make([]model.WriteIntentRecord, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		return b.ForEach(func(k, v []byte) error {
			var rec model.WriteIntentRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("storage: unmarshal write intent %q: %w", string(k), err)
			}
			out = append(out, rec)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Key < out[j].Key
	})
	return out, err
}

// HasUnverifiedIntentForTarget reports whether an unverified dispatched write
// intent exists for the given (action, targetID) pair.
func (s *Store) HasUnverifiedIntentForTarget(action, targetID string) (model.WriteIntentRecord, bool, error) {
	action = strings.TrimSpace(action)
	targetID = strings.TrimSpace(targetID)
	if action == "" || targetID == "" {
		return model.WriteIntentRecord{}, false, nil
	}
	var matched model.WriteIntentRecord
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		return b.ForEach(func(_, v []byte) error {
			var rec model.WriteIntentRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			if rec.Action == action && rec.TargetID == targetID && rec.Status == model.WorkIntentDispatchedUnverified {
				matched = rec
				found = true
			}
			return nil
		})
	})
	return matched, found, err
}

// --- Segment State ---

// GetSegmentState returns the persisted SegmentState (or zero value if unset).
func (s *Store) GetSegmentState() (model.SegmentState, error) {
	var out model.SegmentState
	err := s.db.View(func(tx *bbolt.Tx) error {
		st, ok, err := getJSON[model.SegmentState](tx.Bucket(bucketSegment), keySegmentCurrent)
		if err != nil {
			return err
		}
		if ok {
			out = st
		}
		return nil
	})
	return out, err
}

// SaveSegmentState persists the active SegmentState.
func (s *Store) SaveSegmentState(state model.SegmentState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketSegment), keySegmentCurrent, state)
	})
}

// NextSegmentID allocates and returns the next monotonic segment ID (seg-001, seg-002, ...).
func (s *Store) NextSegmentID() (string, error) {
	var id string
	err := s.db.Update(func(tx *bbolt.Tx) error {
		seq, err := nextCounter(tx, keySeqSegment)
		if err != nil {
			return err
		}
		id = fmt.Sprintf("seg-%03d", seq)
		return nil
	})
	return id, err
}
