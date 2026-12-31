package capability

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
)

// RefreshOperation performs an explicit read-only state readback (V2-19).
// It never re-executes mutating writes, enforces bounded polling with failure backoff
// for read-only poll sources, stops view-scoped polls when CloseView is called,
// and never wakes the model (WokeModel=false).
func (m *Manager) RefreshOperation(ctx context.Context, req model.CapabilityInvokeRequest) (model.CapabilityInvokeResult, *Error) {
	cKey := strings.ToLower(strings.TrimSpace(req.Connection))
	oKey := strings.ToLower(strings.TrimSpace(req.Operation))

	m.mu.Lock()
	mc, ok := m.connections[cKey]
	if !ok {
		m.mu.Unlock()
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_unavailable",
			Message: fmt.Sprintf("capability connection %q is not registered", req.Connection),
		}
	}
	cfg := cloneConnectionConfig(mc.cfg)
	viewID := strings.TrimSpace(req.ViewID)
	isViewAutoPoll := cfg.Readback == model.ReadbackBoundedPoll && viewID != ""
	pollKey := buildRefreshPollKey(oKey, req.ObjectRef, viewID)
	var tracker *refreshPollTracker
	if isViewAutoPoll {
		if mc.pollState == nil {
			mc.pollState = make(map[string]*refreshPollTracker)
		}
		tracker = mc.pollState[pollKey]
		if tracker == nil {
			tracker = &refreshPollTracker{
				currentIntervalMS: cfg.PollIntervalMS,
				viewID:            viewID,
			}
			mc.pollState[pollKey] = tracker
		}
		if tracker.stopped || tracker.attempts >= cfg.PollMaxAttempts {
			attempts := tracker.attempts
			interval := tracker.currentIntervalMS
			stoppedByView := tracker.stopped && tracker.attempts < cfg.PollMaxAttempts
			m.mu.Unlock()
			now := m.nowFn().UTC()
			reason := fmt.Sprintf("bounded polling stopped after %d/%d attempts; no infinite polling", attempts, cfg.PollMaxAttempts)
			if stoppedByView {
				reason = fmt.Sprintf("view %q closed; view-scoped polling stopped (independent background waits unaffected)", req.ViewID)
			}
			return model.CapabilityInvokeResult{
				State:              model.CapabilityStateUnknown,
				Confirmation:       model.ConfirmationNeedsCheck,
				Trackable:          true,
				Source:             fmt.Sprintf("app:%s/%s", cKey, oKey),
				Connection:         cKey,
				Operation:          oKey,
				Kind:               cfg.Kind,
				Account:            cfg.Account,
				ObjectRef:          strings.TrimSpace(req.ObjectRef),
				Summary:            reason,
				PollAttempts:       attempts,
				PollMaxAttempts:    cfg.PollMaxAttempts,
				PollStopped:        true,
				NextPollIntervalMS: interval,
				CheckedAt:          now,
				DelayedNotice:      "Manual refresh required to continue polling.",
				WokeModel:          false,
			}, nil
		}
	}
	m.mu.Unlock()

	res, execErr := m.invokeInternal(ctx, req, true)
	if execErr != nil {
		return res, execErr
	}
	res.WokeModel = false

	if isViewAutoPoll {
		m.mu.Lock()
		if cur, stillExists := m.connections[cKey]; stillExists {
			if t := cur.pollState[pollKey]; t != nil {
				t.attempts++
				if res.State == model.CapabilityStateFailed || res.State == model.CapabilityStateUnknown {
					next := int(math.Round(float64(t.currentIntervalMS) * cfg.PollBackoffFactor))
					if next < t.currentIntervalMS {
						next = t.currentIntervalMS
					}
					if next > maxPollIntervalMS {
						next = maxPollIntervalMS
					}
					t.currentIntervalMS = next
				} else {
					t.currentIntervalMS = cfg.PollIntervalMS
				}
				res.PollAttempts = t.attempts
				res.PollMaxAttempts = cfg.PollMaxAttempts
				res.NextPollIntervalMS = t.currentIntervalMS
				if t.attempts >= cfg.PollMaxAttempts {
					t.stopped = true
					res.PollStopped = true
				}
			}
		}
		m.mu.Unlock()
	} else if cfg.Readback == model.ReadbackBoundedPoll && (res.State == model.CapabilityStateOK || res.State == model.CapabilityStateEmpty) {
		// Explicit manual refresh succeeded: never locked out, and clears prior backoff state for matching object polls.
		m.mu.Lock()
		if cur, stillExists := m.connections[cKey]; stillExists {
			for _, t := range cur.pollState {
				if t != nil && t.viewID == "" {
					t.attempts = 0
					t.stopped = false
					t.currentIntervalMS = cfg.PollIntervalMS
				}
			}
		}
		m.mu.Unlock()
	}

	// Converge matching active watching waits on verified refresh output (PR #55 review item 3).
	m.convergeMatchingWaitsOnRefresh(cKey, oKey, strings.TrimSpace(req.ObjectRef), res)

	return res, nil
}

func (m *Manager) convergeMatchingWaitsOnRefresh(cKey, oKey, objRef string, res model.CapabilityInvokeResult) {
	resObj := strings.TrimSpace(res.ObjectRef)
	if resObj == "" {
		return
	}
	if objRef != "" && resObj != objRef {
		return
	}
	m.mu.RLock()
	var ids []string
	for _, w := range m.waits {
		if w.Connection != cKey || w.Operation != oKey || w.Status != "watching" {
			continue
		}
		if w.ObjectRef != resObj {
			continue
		}
		ids = append(ids, w.ID)
	}
	m.mu.RUnlock()
	slices.Sort(ids)
	for _, id := range ids {
		_ = m.applyReadbackToWait(id, "", "", res)
	}
}

// CloseView stops all view-scoped polling associated with viewID while leaving
// independent background CapabilityWaitRecord entries running undisturbed (V2-19).
func (m *Manager) CloseView(viewID string) int {
	vid := strings.TrimSpace(viewID)
	if vid == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stopped := 0
	for _, mc := range m.connections {
		for _, tracker := range mc.pollState {
			if tracker.viewID == vid && !tracker.stopped {
				tracker.stopped = true
				stopped++
			}
		}
	}
	return stopped
}

// RegisterWait creates a durable, version-anchored deterministic wait (V2-11, V2-19).
// Zero model inference is used to evaluate conditions or emit the single completion notification.
func (m *Manager) RegisterWait(spec model.CapabilityWaitSpec) (model.CapabilityWaitRecord, *Error) {
	cKey := strings.ToLower(strings.TrimSpace(spec.Connection))
	oKey := strings.ToLower(strings.TrimSpace(spec.Operation))
	objRef := strings.TrimSpace(spec.ObjectRef)
	targetRev := strings.TrimSpace(spec.TargetRevision)

	if cKey == "" || oKey == "" {
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "connection and operation are required to register a wait",
		}
	}
	if objRef == "" {
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "object_ref is required to register a deterministic wait",
		}
	}

	m.mu.Lock()
	mc, ok := m.connections[cKey]
	if !ok {
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_unavailable",
			Message: fmt.Sprintf("managed capability connection %q is not registered", spec.Connection),
		}
	}
	if !mc.cfg.Enabled {
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_disabled",
			Message: fmt.Sprintf("cannot watch disabled capability connection %q", cKey),
		}
	}
	var op *model.CapabilityOperationSpec
	for i := range mc.cfg.Operations {
		if mc.cfg.Operations[i].Name == oKey {
			cp := mc.cfg.Operations[i]
			op = &cp
			break
		}
	}
	if op == nil {
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "operation_not_found",
			Message: fmt.Sprintf("operation %q is not exposed on connection %q", spec.Operation, cKey),
		}
	}
	if op.Revoked || op.Exposure == model.ExposureDisabled {
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusForbidden,
			Code:    "action_revoked",
			Message: fmt.Sprintf("cannot watch revoked/disabled operation %s/%s", cKey, oKey),
		}
	}
	if mc.opIncompatible != nil && mc.opIncompatible[oKey] != "" {
		reason := mc.opIncompatible[oKey]
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusConflict,
			Code:    "operation_incompatible",
			Message: fmt.Sprintf("cannot watch incompatible operation %s/%s: %s", cKey, oKey, reason),
		}
	}
	if op.Mutating {
		m.mu.Unlock()
		return model.CapabilityWaitRecord{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "wait_requires_readonly",
			Message: fmt.Sprintf("wait operation %s/%s must be read-only (mutating=false)", cKey, oKey),
		}
	}

	id := strings.TrimSpace(spec.ID)
	if id != "" {
		if _, exists := m.waits[id]; exists {
			m.mu.Unlock()
			return model.CapabilityWaitRecord{}, &Error{
				Status:  http.StatusConflict,
				Code:    "wait_already_exists",
				Message: fmt.Sprintf("wait %q already exists", id),
			}
		}
	} else {
		for {
			cand := fmt.Sprintf("wait-%04d", m.nextWaitSeq.Add(1))
			if _, exists := m.waits[cand]; !exists {
				id = cand
				break
			}
		}
	}
	now := m.nowFn().UTC()
	source := fmt.Sprintf("app:%s/%s", cKey, oKey)
	notifKey := buildWaitNotificationKey(id, source, objRef, targetRev, spec.Condition)

	maxAttempts := spec.PollMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = mc.cfg.PollMaxAttempts
	}
	if maxAttempts > hardPollMaxAttempts {
		maxAttempts = hardPollMaxAttempts
	}
	intervalMS := spec.PollIntervalMS
	if intervalMS <= 0 {
		intervalMS = mc.cfg.PollIntervalMS
	}
	backoff := spec.BackoffFactor
	if backoff < 1.0 {
		backoff = mc.cfg.PollBackoffFactor
	}

	status := "watching"
	blockedReason := ""
	trackable := mc.cfg.Kind != model.CapabilityKindExternalPage && mc.cfg.Readback != model.ReadbackUnobservable
	var nextCheckAt *time.Time
	if !trackable {
		status = "cannot_auto_confirm"
		blockedReason = "unobservable external page has no notification or readback path"
	} else if mc.cfg.Readback == model.ReadbackBoundedPoll {
		t := now.Add(time.Duration(intervalMS) * time.Millisecond)
		nextCheckAt = &t
	}

	rec := model.CapabilityWaitRecord{
		ID:                id,
		Source:            source,
		Connection:        cKey,
		Operation:         oKey,
		ObjectRef:         objRef,
		TargetRevision:    targetRev,
		Args:              slices.Clone(spec.Args),
		Input:             spec.Input,
		Condition:         spec.Condition,
		Status:            status,
		BlockedReason:     blockedReason,
		ReadbackMode:      mc.cfg.Readback,
		Trackable:         trackable,
		NotificationKey:   notifKey,
		PollMaxAttempts:   maxAttempts,
		PollIntervalMS:    intervalMS,
		BackoffFactor:     backoff,
		CurrentIntervalMS: intervalMS,
		NextCheckAt:       nextCheckAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	cp := cloneWaitRecord(rec)
	m.waits[id] = &cp
	m.mu.Unlock()

	if m.persistence.SaveWait != nil {
		if err := m.persistence.SaveWait(rec); err != nil {
			return model.CapabilityWaitRecord{}, &Error{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
	}
	return rec, nil
}

// ListWaits returns all registered deterministic capability waits.
func (m *Manager) ListWaits(connectionFilter string) []model.CapabilityWaitRecord {
	cFilter := strings.ToLower(strings.TrimSpace(connectionFilter))
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]model.CapabilityWaitRecord, 0, len(m.waits))
	for _, w := range m.waits {
		if cFilter != "" && w.Connection != cFilter {
			continue
		}
		out = append(out, cloneWaitRecord(*w))
	}
	slices.SortFunc(out, func(a, b model.CapabilityWaitRecord) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// GetWait retrieves a single wait record by ID.
func (m *Manager) GetWait(waitID string) (model.CapabilityWaitRecord, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	w, ok := m.waits[strings.TrimSpace(waitID)]
	if !ok {
		return model.CapabilityWaitRecord{}, false
	}
	return cloneWaitRecord(*w), true
}

// HandleExternalEvent processes an incoming MCP notification, review/check webhook event,
// reconnect signal, or file-change trigger deterministically without waking the model (V2-11, V2-19).
func (m *Manager) HandleExternalEvent(ctx context.Context, evt model.CapabilityExternalEvent) ([]model.CapabilityEventOutcome, *Error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return nil, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_manager_closed",
			Message: "capability manager is closed",
		}
	}
	cKey := strings.ToLower(strings.TrimSpace(evt.Connection))
	kind := strings.ToLower(strings.TrimSpace(evt.Kind))
	objRef := strings.TrimSpace(evt.ObjectRef)
	evRev := strings.TrimSpace(evt.Revision)
	evID := strings.TrimSpace(evt.EventID)

	if cKey == "" {
		return nil, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "event connection is required",
		}
	}

	// Tool list change ONLY refreshes the MCP tool catalog — never proves a business object changed (capabilities.md §4).
	if kind == "mcp_tool_list_changed" {
		_, probeErr := m.ProbeConnection(ctx, cKey)
		if probeErr != nil {
			return nil, probeErr
		}
		return []model.CapabilityEventOutcome{{
			EventID:          evID,
			Action:           "refreshed_catalog",
			Connection:       cKey,
			Notified:         false,
			WokeModel:        false,
			CatalogRefreshed: true,
			Reason:           "MCP tools/list_changed refreshed managed catalog without asserting business object changes",
		}}, nil
	}

	// Event ID deduplication.
	if evID != "" {
		m.mu.Lock()
		if _, seen := m.seenEventIDs[evID]; seen {
			// Also increment duplicate counter on matching waits for observability.
			for _, w := range m.waits {
				if w.Connection == cKey && (objRef == "" || w.ObjectRef == objRef) {
					w.IgnoredDuplicateEvents++
					w.UpdatedAt = m.nowFn().UTC()
				}
			}
			m.mu.Unlock()
			return []model.CapabilityEventOutcome{{
				EventID:    evID,
				Action:     "ignored_duplicate",
				Connection: cKey,
				ObjectRef:  objRef,
				Notified:   false,
				WokeModel:  false,
				Reason:     fmt.Sprintf("duplicate event_id %q ignored", evID),
			}}, nil
		}
		m.seenEventIDs[evID] = m.nowFn().UTC()
		m.mu.Unlock()
	}

	// Find candidate waits for this connection/object.
	m.mu.Lock()
	var matched []*model.CapabilityWaitRecord
	for _, w := range m.waits {
		if w.Connection != cKey {
			continue
		}
		if kind != "reconnected" && objRef != "" && w.ObjectRef != objRef {
			w.IgnoredIrrelevantEvents++
			continue
		}
		matched = append(matched, w)
	}
	snapshots := make([]model.CapabilityWaitRecord, 0, len(matched))
	for _, w := range matched {
		snapshots = append(snapshots, cloneWaitRecord(*w))
	}
	m.mu.Unlock()

	if len(snapshots) == 0 {
		return []model.CapabilityEventOutcome{{
			EventID:    evID,
			Action:     "ignored_irrelevant",
			Connection: cKey,
			ObjectRef:  objRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     "no matching active wait for connection/object",
		}}, nil
	}

	slices.SortFunc(snapshots, func(a, b model.CapabilityWaitRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	outcomes := make([]model.CapabilityEventOutcome, 0, len(snapshots))

	for _, snap := range snapshots {
		outcome := m.evaluateWaitForEvent(ctx, snap, evt, evRev)
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

func (m *Manager) evaluateWaitForEvent(
	ctx context.Context,
	snap model.CapabilityWaitRecord,
	evt model.CapabilityExternalEvent,
	evRev string,
) model.CapabilityEventOutcome {
	now := m.nowFn().UTC()
	evID := strings.TrimSpace(evt.EventID)

	if !snap.Trackable || snap.Status == "cannot_auto_confirm" {
		return model.CapabilityEventOutcome{
			EventID:    evID,
			Action:     "cannot_auto_confirm",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     "unobservable external page cannot be auto-confirmed",
		}
	}

	if snap.Status == "satisfied" || snap.NotifiedCount > 0 {
		m.mu.Lock()
		var toSave *model.CapabilityWaitRecord
		if w, ok := m.waits[snap.ID]; ok {
			w.IgnoredDuplicateEvents++
			w.UpdatedAt = now
			cp := cloneWaitRecord(*w)
			toSave = &cp
		}
		m.mu.Unlock()
		if toSave != nil && m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(*toSave)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "ignored_duplicate",
			WaitID:         snap.ID,
			Connection:     snap.Connection,
			ObjectRef:      snap.ObjectRef,
			TargetRevision: snap.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Reason:         "wait already satisfied and notified once; duplicate arrival ignored",
		}
	}

	if snap.Status == "blocked" || snap.Status == "cancelled" {
		return model.CapabilityEventOutcome{
			EventID:    evID,
			Action:     "wait_blocked",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     fmt.Sprintf("wait is %s: %s", snap.Status, snap.BlockedReason),
		}
	}

	// Pre-check stale revision from event metadata before trusting any approval/completion payload (V2-11).
	if evRev != "" && snap.TargetRevision != "" && evRev != snap.TargetRevision {
		m.mu.Lock()
		var toSave *model.CapabilityWaitRecord
		if w, ok := m.waits[snap.ID]; ok {
			w.IgnoredStaleEvents++
			w.UpdatedAt = now
			cp := cloneWaitRecord(*w)
			toSave = &cp
		}
		m.mu.Unlock()
		if toSave != nil && m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(*toSave)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "ignored_stale_revision",
			WaitID:         snap.ID,
			Connection:     snap.Connection,
			ObjectRef:      snap.ObjectRef,
			TargetRevision: snap.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Reason:         fmt.Sprintf("event revision %q does not match current target_revision %q; stale review ignored", evRev, snap.TargetRevision),
		}
	}

	// Verify live object state via read-only readback (never trust raw notification without verifying revision!).
	// Omit ExpectedRevision here so applyReadbackToWait inspects live res.TargetRevision directly.
	res, execErr := m.invokeInternal(ctx, model.CapabilityInvokeRequest{
		Connection: snap.Connection,
		Operation:  snap.Operation,
		Args:       snap.Args,
		Input:      snap.Input,
		ObjectRef:  snap.ObjectRef,
	}, true)
	if execErr != nil {
		m.mu.Lock()
		var toSave *model.CapabilityWaitRecord
		if w, ok := m.waits[snap.ID]; ok {
			if execErr.Code == "action_revoked" || execErr.Code == "operation_incompatible" || execErr.Code == "capability_disabled" {
				w.Status = "blocked"
				w.BlockedReason = execErr.Message
			}
			w.UpdatedAt = now
			cp := cloneWaitRecord(*w)
			toSave = &cp
		}
		m.mu.Unlock()
		if toSave != nil && m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(*toSave)
		}
		return model.CapabilityEventOutcome{
			EventID:    evID,
			Action:     "wait_blocked",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     execErr.Message,
		}
	}

	return m.applyReadbackToWait(snap.ID, evID, evRev, res)
}

const defaultWaitPollConcurrency = 4

// HasDueWaitPolls reports whether any active ReadbackBoundedPoll wait has
// NextCheckAt <= now without executing external I/O.
func (m *Manager) HasDueWaitPolls(now time.Time) bool {
	if now.IsZero() {
		now = m.nowFn().UTC()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return false
	}
	for _, w := range m.waits {
		if w.Status != "watching" || !w.Trackable || w.ReadbackMode != model.ReadbackBoundedPoll {
			continue
		}
		if w.NextCheckAt != nil && !w.NextCheckAt.After(now) {
			return true
		}
	}
	return false
}

// ProcessDueWaitPolls evaluates all active ReadbackBoundedPoll waits whose NextCheckAt <= now (PR #55 review item 3).
// Invoked from Core's scheduler tick with zero LLM inference.
func (m *Manager) ProcessDueWaitPolls(ctx context.Context, now time.Time) []model.CapabilityEventOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	if now.IsZero() {
		now = m.nowFn().UTC()
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil
	}
	var dueIDs []string
	for _, w := range m.waits {
		if w.Status != "watching" || !w.Trackable || w.ReadbackMode != model.ReadbackBoundedPoll {
			continue
		}
		if w.NextCheckAt != nil && !w.NextCheckAt.After(now) {
			dueIDs = append(dueIDs, w.ID)
		}
	}
	m.mu.RUnlock()

	if len(dueIDs) == 0 {
		return nil
	}

	slices.Sort(dueIDs)
	if len(dueIDs) == 1 {
		if ctx.Err() != nil {
			return nil
		}
		if out, err := m.EvaluateWaitPoll(ctx, dueIDs[0]); err == nil {
			return []model.CapabilityEventOutcome{out}
		}
		return nil
	}

	type pollResult struct {
		outcome model.CapabilityEventOutcome
		ok      bool
	}
	results := make([]pollResult, len(dueIDs))
	workers := defaultWaitPollConcurrency
	if len(dueIDs) < workers {
		workers = len(dueIDs)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				if out, err := m.EvaluateWaitPoll(ctx, dueIDs[idx]); err == nil {
					results[idx] = pollResult{outcome: out, ok: true}
				}
			}
		}()
	}

dispatch:
	for idx := range dueIDs {
		select {
		case <-ctx.Done():
			break dispatch
		case jobs <- idx:
		}
	}
	close(jobs)
	wg.Wait()

	outcomes := make([]model.CapabilityEventOutcome, 0, len(dueIDs))
	for _, r := range results {
		if r.ok {
			outcomes = append(outcomes, r.outcome)
		}
	}
	return outcomes
}

// EvaluateWaitPoll runs one bounded poll step for waitID (zero inference, backoff on failure, hard stop at PollMaxAttempts).
func (m *Manager) EvaluateWaitPoll(ctx context.Context, waitID string) (model.CapabilityEventOutcome, *Error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return model.CapabilityEventOutcome{}, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "poll_cancelled",
			Message: fmt.Sprintf("wait poll %q cancelled: %v", waitID, ctx.Err()),
		}
	}
	snap, ok := m.GetWait(waitID)
	if !ok {
		return model.CapabilityEventOutcome{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "wait_not_found",
			Message: fmt.Sprintf("wait %q not found", waitID),
		}
	}
	if !snap.Trackable || snap.Status == "cannot_auto_confirm" {
		return model.CapabilityEventOutcome{
			Action:     "cannot_auto_confirm",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     "unobservable external page cannot be polled or auto-confirmed",
		}, nil
	}
	if snap.Status == "satisfied" {
		return model.CapabilityEventOutcome{
			Action:         "ignored_duplicate",
			WaitID:         snap.ID,
			Connection:     snap.Connection,
			ObjectRef:      snap.ObjectRef,
			TargetRevision: snap.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Reason:         "wait already satisfied",
		}, nil
	}
	if snap.Status == "blocked" || snap.Status == "cancelled" {
		return model.CapabilityEventOutcome{
			Action:     "wait_blocked",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     fmt.Sprintf("wait is %s: %s", snap.Status, snap.BlockedReason),
		}, nil
	}
	if snap.PollAttempts >= snap.PollMaxAttempts {
		m.mu.Lock()
		var toSave *model.CapabilityWaitRecord
		if w, exists := m.waits[snap.ID]; exists {
			w.Status = "needs_check"
			w.BlockedReason = fmt.Sprintf("poll budget exhausted (%d/%d attempts)", w.PollAttempts, w.PollMaxAttempts)
			w.NextCheckAt = nil
			w.UpdatedAt = m.nowFn().UTC()
			cp := cloneWaitRecord(*w)
			toSave = &cp
		}
		m.mu.Unlock()
		if toSave != nil && m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(*toSave)
		}
		return model.CapabilityEventOutcome{
			Action:     "poll_budget_exhausted",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     fmt.Sprintf("bounded poll stopped at %d/%d attempts", snap.PollAttempts, snap.PollMaxAttempts),
		}, nil
	}

	res, execErr := m.invokeInternal(ctx, model.CapabilityInvokeRequest{
		Connection: snap.Connection,
		Operation:  snap.Operation,
		Args:       snap.Args,
		Input:      snap.Input,
		ObjectRef:  snap.ObjectRef,
	}, true)
	if ctx.Err() != nil && (execErr != nil || res.State != model.CapabilityStateOK) {
		return model.CapabilityEventOutcome{}, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "poll_cancelled",
			Message: fmt.Sprintf("wait poll %q cancelled: %v", snap.ID, ctx.Err()),
		}
	}
	if execErr != nil {
		now := m.nowFn().UTC()
		m.mu.Lock()
		var toSave *model.CapabilityWaitRecord
		if w, exists := m.waits[snap.ID]; exists {
			if execErr.Code == "action_revoked" || execErr.Code == "operation_incompatible" || execErr.Code == "capability_disabled" {
				w.Status = "blocked"
				w.BlockedReason = execErr.Message
				w.NextCheckAt = nil
			}
			w.UpdatedAt = now
			cp := cloneWaitRecord(*w)
			toSave = &cp
		}
		m.mu.Unlock()
		if toSave != nil && m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(*toSave)
		}
		return model.CapabilityEventOutcome{
			Action:     "wait_blocked",
			WaitID:     snap.ID,
			Connection: snap.Connection,
			ObjectRef:  snap.ObjectRef,
			Notified:   false,
			WokeModel:  false,
			Reason:     execErr.Message,
		}, nil
	}

	outcome := m.applyReadbackToWait(snap.ID, "", "", res)

	// Update poll counter & backoff schedule.
	now := m.nowFn().UTC()
	m.mu.Lock()
	var toSave *model.CapabilityWaitRecord
	if w, exists := m.waits[snap.ID]; exists {
		w.PollAttempts++
		if w.Status == "watching" {
			if res.State == model.CapabilityStateFailed || res.State == model.CapabilityStateUnknown {
				next := int(math.Round(float64(w.CurrentIntervalMS) * w.BackoffFactor))
				if next > maxPollIntervalMS {
					next = maxPollIntervalMS
				}
				w.CurrentIntervalMS = next
			} else {
				w.CurrentIntervalMS = w.PollIntervalMS
			}
			if w.PollAttempts >= w.PollMaxAttempts {
				w.Status = "needs_check"
				w.BlockedReason = fmt.Sprintf("poll budget exhausted (%d/%d attempts)", w.PollAttempts, w.PollMaxAttempts)
				w.NextCheckAt = nil
			} else {
				nextAt := now.Add(time.Duration(w.CurrentIntervalMS) * time.Millisecond)
				w.NextCheckAt = &nextAt
			}
		} else {
			w.NextCheckAt = nil
		}
		w.UpdatedAt = now
		cp := cloneWaitRecord(*w)
		toSave = &cp
	}
	m.mu.Unlock()
	if toSave != nil && m.persistence.SaveWait != nil {
		_ = m.persistence.SaveWait(*toSave)
	}
	return outcome, nil
}

func (m *Manager) applyReadbackToWait(waitID, evID, evRev string, res model.CapabilityInvokeResult) model.CapabilityEventOutcome {
	now := m.nowFn().UTC()
	resCopy := res
	resCopy.WokeModel = false

	m.mu.Lock()
	w, ok := m.waits[waitID]
	if !ok {
		m.mu.Unlock()
		return model.CapabilityEventOutcome{
			EventID:   evID,
			Action:    "ignored_irrelevant",
			WaitID:    waitID,
			Notified:  false,
			WokeModel: false,
		}
	}

	// Re-check single-notification idempotency under lock to prevent concurrent duplicate notifications.
	if w.Status == "satisfied" || w.NotifiedCount > 0 || m.notifiedKeys[w.NotificationKey] {
		w.IgnoredDuplicateEvents++
		w.UpdatedAt = now
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "ignored_duplicate",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: cp.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         "notification key already delivered; duplicate suppressed",
		}
	}

	w.LastConfirmedState = res.State
	if res.TargetRevision != "" {
		w.LastConfirmedRevision = res.TargetRevision
	}
	if res.ConfirmedAt != nil {
		t := *res.ConfirmedAt
		w.LastConfirmedAt = &t
	}
	w.UpdatedAt = now

	// Never treat failed, empty, accepted, or unknown (missing fields/timeout/disconnect) as passing!
	if res.State != model.CapabilityStateOK {
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "wait_still_pending",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: cp.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         fmt.Sprintf("readback state is %s (%s); condition not satisfied", res.State, res.Summary),
		}
	}

	// Verify revision matches target_revision (V2-11: never count old or unconfirmed revision as current commit!).
	actualRev := strings.TrimSpace(res.TargetRevision)
	if w.TargetRevision != "" && actualRev == "" {
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "wait_still_pending",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: w.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         fmt.Sprintf("readback omitted target revision; cannot confirm pinned target_revision %q (revision_unconfirmed)", w.TargetRevision),
		}
	}
	if evRev != "" && actualRev != "" && evRev != actualRev {
		w.IgnoredStaleEvents++
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "ignored_stale_revision",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: actualRev,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         fmt.Sprintf("event revision %q is stale relative to live revision %q", evRev, actualRev),
		}
	}
	if w.TargetRevision != "" && actualRev != w.TargetRevision {
		w.IgnoredStaleEvents++
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "ignored_stale_revision",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: w.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         fmt.Sprintf("live revision %q does not match pinned target_revision %q", actualRev, w.TargetRevision),
		}
	}

	// Strictly evaluate deterministic structured condition (never free-text ambiguity!).
	matched, condReason := evaluateWaitCondition(w.Condition, res.Structured)
	if !matched {
		cp := cloneWaitRecord(*w)
		m.mu.Unlock()
		if m.persistence.SaveWait != nil {
			_ = m.persistence.SaveWait(cp)
		}
		return model.CapabilityEventOutcome{
			EventID:        evID,
			Action:         "wait_still_pending",
			WaitID:         waitID,
			Connection:     cp.Connection,
			ObjectRef:      cp.ObjectRef,
			TargetRevision: cp.TargetRevision,
			Notified:       false,
			WokeModel:      false,
			Result:         &resCopy,
			Reason:         condReason,
		}
	}

	// Condition satisfied on confirmed target revision -> mark satisfied & emit exactly ONE notification!
	m.notifiedKeys[w.NotificationKey] = true
	w.Status = "satisfied"
	w.NotifiedCount = 1
	w.NextCheckAt = nil
	w.UpdatedAt = now
	satisfiedCopy := cloneWaitRecord(*w)
	onNotify := m.onNotify
	m.mu.Unlock()

	if m.persistence.SaveWait != nil {
		_ = m.persistence.SaveWait(satisfiedCopy)
	}
	if onNotify != nil {
		onNotify(satisfiedCopy, resCopy)
	}

	return model.CapabilityEventOutcome{
		EventID:        evID,
		Action:         "wait_satisfied_notified",
		WaitID:         waitID,
		Connection:     satisfiedCopy.Connection,
		ObjectRef:      satisfiedCopy.ObjectRef,
		TargetRevision: firstNonEmpty(actualRev, satisfiedCopy.TargetRevision),
		Notified:       true,
		WokeModel:      false,
		Result:         &resCopy,
		Reason:         condReason,
	}
}

// HandleFileChangeReadback coalesces file change notifications, reads actual file content
// and content digest (rather than trusting mtime/exit code alone), wraps untrusted content
// with D41 nonce fence, and preserves unsaved drafts on conflict (V2-19).
func (m *Manager) HandleFileChangeReadback(
	path string,
	expectedRevision string,
	hasUnsavedDraft bool,
	coalescedEvents int,
) model.CapabilityFileReadbackResult {
	now := m.nowFn().UTC()
	if coalescedEvents <= 0 {
		coalescedEvents = 1
	}
	m.mu.RLock()
	reader := m.fileReader
	m.mu.RUnlock()

	data, _, err := reader(path)
	if err != nil {
		return model.CapabilityFileReadbackResult{
			Path:             path,
			State:            model.CapabilityStateFailed,
			Confirmation:     model.ConfirmationRefreshFailed,
			ExpectedRevision: expectedRevision,
			DraftPreserved:   hasUnsavedDraft,
			CoalescedEvents:  coalescedEvents,
			CheckedAt:        now,
			WokeModel:        false,
			Summary:          fmt.Sprintf("file readback failed for %s: %v", path, err),
		}
	}

	sum := sha256.Sum256(data)
	diskRev := "sha256:" + hex.EncodeToString(sum[:8])
	conflict := expectedRevision != "" && diskRev != expectedRevision
	trimmed := strings.TrimSpace(string(data))

	state := model.CapabilityStateOK
	if trimmed == "" {
		state = model.CapabilityStateEmpty
	}
	confirmation := model.ConfirmationConfirmed
	summary := fmt.Sprintf("coalesced %d file event(s); confirmed %s @ %s", coalescedEvents, path, diskRev)
	if hasUnsavedDraft && conflict {
		confirmation = model.ConfirmationNeedsCheck
		summary = fmt.Sprintf("disk file %s changed to %s (expected %s); preserved unsaved draft without overwriting", path, diskRev, expectedRevision)
	}

	fenced := ""
	wrapped := false
	if trimmed != "" {
		fenced = m.wrapExternal("file:"+path, trimmed)
		wrapped = true
	}

	return model.CapabilityFileReadbackResult{
		Path:             path,
		State:            state,
		Confirmation:     confirmation,
		DiskRevision:     diskRev,
		ExpectedRevision: expectedRevision,
		DraftPreserved:   hasUnsavedDraft,
		ConflictDetected: conflict,
		CoalescedEvents:  coalescedEvents,
		Content:          fenced,
		Wrapped:          wrapped,
		CheckedAt:        now,
		WokeModel:        false,
		Summary:          summary,
	}
}

func evaluateWaitCondition(cond model.CapabilityWaitCondition, structured map[string]any) (bool, string) {
	if structured == nil {
		return false, "no structured fields returned; cannot verify condition deterministically"
	}

	if decision := strings.TrimSpace(cond.ReviewDecision); decision != "" {
		actual := extractStringField(structured, "reviewDecision", "review_decision")
		if !strings.EqualFold(actual, decision) {
			return false, fmt.Sprintf("review_decision is %q, waiting for %q", actual, decision)
		}
	}

	if cond.RequiredChecksPassed {
		checksVal, exists := structured["checks_passed"]
		if !exists {
			// Also support statusCheckRollup == "SUCCESS"
			rollup := extractStringField(structured, "checks_status", "statusCheckRollup")
			if !strings.EqualFold(rollup, "SUCCESS") && !strings.EqualFold(rollup, "PASSED") {
				return false, fmt.Sprintf("required checks not yet passed (checks_status=%q)", rollup)
			}
		} else {
			passed, ok := checksVal.(bool)
			if !ok || !passed {
				return false, "required checks_passed is false"
			}
		}
	}

	if len(cond.RequiredApprovers) > 0 {
		approvers := extractStringSlice(structured["approvers"])
		for _, reqApprover := range cond.RequiredApprovers {
			if !slices.Contains(approvers, reqApprover) {
				return false, fmt.Sprintf("required approver %q has not approved current revision", reqApprover)
			}
		}
	}

	if field := strings.TrimSpace(cond.Field); field != "" {
		actual := extractStringField(structured, field)
		if actual == "" {
			if b, ok := structured[field].(bool); ok {
				if b {
					actual = "true"
				} else {
					actual = "false"
				}
			}
		}
		if actual != cond.Equals {
			return false, fmt.Sprintf("field %q is %q, waiting for %q", field, actual, cond.Equals)
		}
	}

	return true, "deterministic condition satisfied on confirmed target revision"
}

func extractStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		if strArr, ok2 := raw.([]string); ok2 {
			return strArr
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, isStr := item.(string); isStr && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func buildWaitNotificationKey(waitID, source, objectRef, targetRevision string, cond model.CapabilityWaitCondition) string {
	condJSON, _ := json.Marshal(cond)
	return fmt.Sprintf("%s|%s|%s|%s|%s", waitID, source, objectRef, targetRevision, string(condJSON))
}

func buildRefreshPollKey(opName, objectRef, viewID string) string {
	return fmt.Sprintf("%s|%s|%s", opName, strings.TrimSpace(objectRef), strings.TrimSpace(viewID))
}

func defaultFileReader(path string) ([]byte, time.Time, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, st.ModTime().UTC(), nil
}
