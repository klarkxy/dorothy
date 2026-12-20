package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// GV-06 UI sentinel errors for host-trusted on-demand refresh.
var (
	ErrDeepViewNotRefreshable      = errors.New("deepui card is static, streaming, historical, or unverified and cannot refresh")
	ErrDeepViewRefreshUnavailable  = errors.New("generated view refresh bridge unavailable")
	ErrDeepViewRefreshAccessDenied = errors.New("generated view refresh access revoked or out of scope")
)

// DeepViewRefreshState captures per-card host-owned refresh status, coverage,
// diff, last confirmed snapshot time, and revoked cache-hiding state (GV-06).
type DeepViewRefreshState struct {
	Status                   model.RefreshOutcomeStatus
	Refreshing               bool
	LastRequestID            string
	LastGeneration           uint64
	LastRunID                string
	LastConfirmedSnapshotID  string
	LastConfirmedAt          time.Time
	Coverage                 model.SnapshotCoverage
	Diff                     *model.SnapshotDiffSummary
	FailureCode              string
	FailureReason            string
	CacheHidden              bool
	HistoricalOnly           bool
	TargetTableID            string
	DeduplicatedCount        int
	StaleDiscardedCount      int
	ModelTurns               int  // invariant: always 0
	BackgroundPollingEnabled bool // invariant: always false
}

// DeepViewRefreshMetrics tracks UI-side GV-06 counters for automated verification.
type DeepViewRefreshMetrics struct {
	RequestsReceived         int
	BridgeCalls              int
	DeduplicatedClicks       int
	AppliedSnapshots         int
	PartialResults           int
	FailedResults            int
	RevokedHideCount         int
	StaleDiscardedCount      int
	ModelTurns               int  // invariant: always 0
	BackgroundPollingEnabled bool // invariant: always false
}

type uiInFlightRefresh struct {
	requestID string
	done      chan struct{}
	resp      model.GeneratedViewRefreshResponse
	err       error
}

// DeepViewRefreshController owns the trusted host Refresh button lifecycle for
// finalized DeepUI cards and expanded side WebViews (D170, GV-06 step 3).
//
// Security & lifecycle invariants:
//   - Only host chrome calls RefreshCard; model-authored buttons and side
//     WebView messages can NEVER invoke Core refresh queries.
//   - Static cards and historical replay cards report CanRefresh() == false and
//     NEVER invoke the bridge.
//   - Zero timers, zero goroutine pollers: BackgroundPollingEnabled() == false.
//   - Duplicate clicks sharing a RequestID coalesce onto a single Core call.
//   - Out-of-order responses with lower RefreshGeneration are discarded without
//     overwriting newer snapshots.
//   - Local presentation revision, table filters, sort order, and user inputs
//     are preserved across verified snapshot updates.
//   - Revocation or out-of-scope errors immediately hide cached rows.
type DeepViewRefreshController struct {
	mu       sync.Mutex
	state    *State
	sideHost *DeepViewSideAppHost
	bridge   GeneratedViewRefreshBridge
	caller   model.CallerIdentity
	clientID string

	genByCard     map[string]uint64
	inFlightByReq map[string]*uiInFlightRefresh
	metrics       DeepViewRefreshMetrics
}

// NewDeepViewRefreshController creates a host-owned refresh controller bound to
// State, optional DeepViewSideAppHost, and GeneratedViewRefreshBridge.
func NewDeepViewRefreshController(
	st *State,
	sideHost *DeepViewSideAppHost,
	bridge GeneratedViewRefreshBridge,
	caller model.CallerIdentity,
	clientID string,
) *DeepViewRefreshController {
	if caller.Kind == "" {
		caller = model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	}
	return &DeepViewRefreshController{
		state:          st,
		sideHost:       sideHost,
		bridge:         bridge,
		caller:         caller,
		clientID:       strings.TrimSpace(clientID),
		genByCard:     make(map[string]uint64),
		inFlightByReq: make(map[string]*uiInFlightRefresh),
	}
}

// BackgroundPollingEnabled always returns false (D170, GV-06-2).
func (c *DeepViewRefreshController) BackgroundPollingEnabled() bool {
	return false
}

// Metrics returns a copy of GV-06 refresh counters.
func (c *DeepViewRefreshController) Metrics() DeepViewRefreshMetrics {
	if c == nil {
		return DeepViewRefreshMetrics{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.metrics
	m.ModelTurns = 0
	m.BackgroundPollingEnabled = false
	return m
}

// AttachVerifiedSnapshot attaches a Core-verified factual snapshot and
// DefinitionID onto cardKey and projects its verified rows into bound tables
// while preserving local filters, sort order, and user inputs.
func (c *DeepViewRefreshController) AttachVerifiedSnapshot(
	cardKey string,
	defID string,
	snap model.GeneratedViewResultSnapshot,
	historicalOnly bool,
) bool {
	if c == nil || c.state == nil {
		return false
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.deepView == nil {
		return false
	}
	card := c.state.deepView.cards[cardKey]
	if card == nil {
		return false
	}
	snapCopy := snap
	card.generatedViewID = strings.TrimSpace(defID)
	card.snapshotID = snap.SnapshotID
	card.resultSnapshot = &snapCopy
	if !snap.ObservedAt.IsZero() {
		card.observedAt = snap.ObservedAt
	}
	applySnapshotToCardTablesLocked(card, &snapCopy)
	rs := ensureCardRefreshStateLocked(card)
	rs.HistoricalOnly = historicalOnly
	rs.CacheHidden = false
	rs.Coverage = snap.Coverage
	if snap.IsVerified() {
		rs.LastConfirmedSnapshotID = snap.SnapshotID
		rs.LastConfirmedAt = snap.ObservedAt
	}
	card.localStateVersion++
	return true
}

// CanRefresh reports whether the host should display and enable the trusted
// Refresh button for cardKey. Static cards, streaming/aborted/degraded cards,
// historical replays, and revoked cards ALWAYS return false (GV-06).
func (c *DeepViewRefreshController) CanRefresh(cardKey string) bool {
	if c == nil || c.state == nil {
		return false
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.deepView == nil {
		return false
	}
	card := c.state.deepView.cards[cardKey]
	if card == nil || card.actionsDisabled(false) || card.resultSnapshot == nil {
		return false
	}
	if card.refreshState != nil && (card.refreshState.HistoricalOnly || card.refreshState.CacheHidden) {
		return false
	}
	return card.resultSnapshot.IsRefreshable() && strings.TrimSpace(card.effectiveGeneratedViewID()) != ""
}

// RefreshState returns a snapshot copy of the card's current refresh state.
func (c *DeepViewRefreshController) RefreshState(cardKey string) (DeepViewRefreshState, bool) {
	if c == nil || c.state == nil {
		return DeepViewRefreshState{}, false
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.deepView == nil {
		return DeepViewRefreshState{}, false
	}
	card := c.state.deepView.cards[cardKey]
	if card == nil || card.refreshState == nil {
		return DeepViewRefreshState{}, false
	}
	cp := *card.refreshState
	cp.ModelTurns = 0
	cp.BackgroundPollingEnabled = false
	return cp, true
}

// RefreshCardOptions carries optional per-click request metadata.
type RefreshCardOptions struct {
	RequestID       string
	ViewerSegmentID string
	AttemptEpoch    uint64
	Dark            bool
	BudgetOverride  *model.ReflexBudget
	ForceGeneration uint64 // optional explicit generation for out-of-order tests
}

// RefreshCard executes a host-trusted, model-free on-demand refresh for cardKey.
// It deduplicates repeated clicks sharing RequestID, fences out-of-order replies,
// preserves local filters/sorts/presentation revision, and hides cached data on
// revocation or out-of-scope errors.
func (c *DeepViewRefreshController) RefreshCard(
	ctx context.Context,
	cardKey string,
	opts RefreshCardOptions,
) (model.GeneratedViewRefreshResponse, error) {
	if c == nil || c.state == nil {
		return model.GeneratedViewRefreshResponse{}, ErrDeepViewNotFound
	}
	if c.bridge == nil {
		return model.GeneratedViewRefreshResponse{}, ErrDeepViewRefreshUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	c.metrics.RequestsReceived++
	c.mu.Unlock()

	// 1. Read card coordinates and verify refreshability under State.mu, then unlock
	// BEFORE calling Core (strict lock-order hygiene).
	c.state.mu.Lock()
	if c.state.deepView == nil {
		c.state.mu.Unlock()
		return model.GeneratedViewRefreshResponse{}, ErrDeepViewNotFound
	}
	card := c.state.deepView.cards[cardKey]
	if card == nil {
		c.state.mu.Unlock()
		return model.GeneratedViewRefreshResponse{}, ErrDeepViewNotFound
	}
	if card.actionsDisabled(false) || card.resultSnapshot == nil || !card.resultSnapshot.IsRefreshable() {
		c.state.mu.Unlock()
		return model.GeneratedViewRefreshResponse{
			Status:                   model.RefreshStatusStaticNotRefreshable,
			ModelTurns:               0,
			PersistentRulesCreated:   0,
			BackgroundPollingEnabled: false,
		}, ErrDeepViewNotRefreshable
	}
	rs := ensureCardRefreshStateLocked(card)
	if rs.HistoricalOnly {
		c.state.mu.Unlock()
		return model.GeneratedViewRefreshResponse{
			Status:                   model.RefreshStatusStaticNotRefreshable,
			FailureCode:              "historical_replay_forbidden",
			ModelTurns:               0,
			PersistentRulesCreated:   0,
			BackgroundPollingEnabled: false,
		}, ErrDeepViewNotRefreshable
	}

	defID := card.effectiveGeneratedViewID()
	presRev := card.effectivePresentationRev()
	var srcCopy *model.GeneratedViewSourceKey
	if card.sourceKey != nil {
		cp := *card.sourceKey
		srcCopy = &cp
	}
	viewerSegID := strings.TrimSpace(opts.ViewerSegmentID)
	if viewerSegID == "" {
		viewerSegID = card.segmentID
	}
	c.state.mu.Unlock()

	// 2. Coalesce duplicate in-flight clicks sharing the same RequestID and allocate
	// monotonic refresh generation for out-of-order response fencing.
	reqID := strings.TrimSpace(opts.RequestID)
	c.mu.Lock()
	if reqID != "" {
		flightKey := cardKey + "|" + reqID
		if existing := c.inFlightByReq[flightKey]; existing != nil {
			c.metrics.DeduplicatedClicks++
			c.mu.Unlock()
			select {
			case <-existing.done:
			case <-ctx.Done():
				return model.GeneratedViewRefreshResponse{Status: model.RefreshStatusTimeout}, ctx.Err()
			}
			out := existing.resp
			out.Deduplicated = true
			return out, existing.err
		}
	}

	var gen uint64
	if opts.ForceGeneration > 0 {
		gen = opts.ForceGeneration
		if gen > c.genByCard[cardKey] {
			c.genByCard[cardKey] = gen
		}
	} else {
		c.genByCard[cardKey]++
		gen = c.genByCard[cardKey]
	}
	if reqID == "" {
		reqID = fmt.Sprintf("ui-refresh-%s-%d", defID, gen)
	}

	flightKey := cardKey + "|" + reqID
	flight := &uiInFlightRefresh{requestID: reqID, done: make(chan struct{})}
	c.inFlightByReq[flightKey] = flight
	c.metrics.BridgeCalls++
	caller := c.caller
	clientID := c.clientID
	c.mu.Unlock()

	// Mark refreshing status briefly under State.mu.
	c.state.mu.Lock()
	if c.state.deepView != nil {
		if cardNow := c.state.deepView.cards[cardKey]; cardNow != nil {
			rState := ensureCardRefreshStateLocked(cardNow)
			rState.Refreshing = true
			rState.LastRequestID = reqID
		}
	}
	c.state.mu.Unlock()

	req := model.GeneratedViewRefreshRequest{
		DefinitionID:            defID,
		SourceKey:               srcCopy,
		ViewerSegmentID:         viewerSegID,
		ExpectedPresentationRev: presRev,
		RequestID:               reqID,
		RefreshGeneration:       gen,
		AttemptEpoch:            opts.AttemptEpoch,
		ClientID:                clientID,
		BudgetOverride:          opts.BudgetOverride,
	}

	resp, bridgeErr := c.bridge.RefreshGeneratedViewBridge(ctx, caller, req)

	// 3. Apply response to card state with strict generation fencing and cache hiding.
	applyErr := c.applyRefreshResponse(cardKey, gen, resp, bridgeErr, opts.Dark)

	c.mu.Lock()
	flight.resp = resp
	flight.err = applyErr
	if c.inFlightByReq[flightKey] == flight {
		delete(c.inFlightByReq, flightKey)
	}
	c.mu.Unlock()
	close(flight.done)

	return resp, applyErr
}

func (c *DeepViewRefreshController) applyRefreshResponse(
	cardKey string,
	gen uint64,
	resp model.GeneratedViewRefreshResponse,
	bridgeErr error,
	dark bool,
) error {
	needSideSync := false

	c.state.mu.Lock()
	card := (*deepViewCardState)(nil)
	if c.state.deepView != nil {
		card = c.state.deepView.cards[cardKey]
	}
	if card == nil {
		c.state.mu.Unlock()
		return bridgeErr
	}
	rs := ensureCardRefreshStateLocked(card)
	rs.Refreshing = false

	// UI-side generation fencing: never allow an older response to overwrite a newer one!
	if gen > 0 && rs.LastGeneration > 0 && gen < rs.LastGeneration &&
		resp.Status != model.RefreshStatusRevoked && resp.Status != model.RefreshStatusOutOfScope {
		rs.StaleDiscardedCount++
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.StaleDiscardedCount++
		c.mu.Unlock()
		return nil
	}

	switch {
	case resp.HideCachedData || resp.Status == model.RefreshStatusRevoked || resp.Status == model.RefreshStatusOutOfScope:
		// Fail closed: immediately hide cached rows & object refs on revocation/out-of-scope!
		rs.Status = resp.Status
		if rs.Status == "" {
			rs.Status = model.RefreshStatusRevoked
		}
		rs.CacheHidden = true
		rs.FailureCode = resp.FailureCode
		rs.FailureReason = resp.FailureReason
		hideCardCachedDataLocked(card)
		card.localStateVersion++
		needSideSync = true
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.RevokedHideCount++
		c.mu.Unlock()
		if needSideSync && c.sideHost != nil {
			c.sideHost.SyncCardToSideView(cardKey, dark)
		}
		if bridgeErr != nil {
			return bridgeErr
		}
		return ErrDeepViewRefreshAccessDenied

	case resp.Status == model.RefreshStatusStaleDiscarded:
		rs.StaleDiscardedCount++
		rs.FailureCode = resp.FailureCode
		rs.FailureReason = resp.FailureReason
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.StaleDiscardedCount++
		c.mu.Unlock()
		return nil

	case resp.Status == model.RefreshStatusVerified && resp.Snapshot != nil:
		snapCopy := *resp.Snapshot
		card.resultSnapshot = &snapCopy
		card.snapshotID = snapCopy.SnapshotID
		if !snapCopy.ObservedAt.IsZero() {
			card.observedAt = snapCopy.ObservedAt
		}
		// Update bound table rows while strictly preserving presentationRev,
		// local tableFilterCol/tableFilterVal, sortCol/sortAsc, and user-edited values!
		applySnapshotToCardTablesLocked(card, &snapCopy)
		rs.Status = model.RefreshStatusVerified
		rs.CacheHidden = false
		rs.LastGeneration = max(rs.LastGeneration, gen)
		rs.LastRunID = resp.RunID
		rs.LastConfirmedSnapshotID = snapCopy.SnapshotID
		rs.LastConfirmedAt = snapCopy.ObservedAt
		rs.Coverage = snapCopy.Coverage
		rs.Diff = resp.Diff
		rs.FailureCode = ""
		rs.FailureReason = ""
		if resp.Deduplicated {
			rs.DeduplicatedCount++
		}
		card.localStateVersion++
		needSideSync = true
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.AppliedSnapshots++
		c.mu.Unlock()

	case resp.Status == model.RefreshStatusPartial:
		// Report explicit partial status + missing pages/gaps WITHOUT clobbering
		// the last confirmed snapshot rows already rendered in the card!
		rs.Status = model.RefreshStatusPartial
		rs.LastRunID = resp.RunID
		rs.Coverage = resp.Coverage
		rs.Diff = resp.Diff
		if !resp.LastConfirmedAt.IsZero() {
			rs.LastConfirmedAt = resp.LastConfirmedAt
		}
		if resp.PreservedSnapshotID != "" {
			rs.LastConfirmedSnapshotID = resp.PreservedSnapshotID
		}
		rs.FailureCode = resp.FailureCode
		rs.FailureReason = resp.FailureReason
		card.localStateVersion++
		needSideSync = true
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.PartialResults++
		c.mu.Unlock()

	default:
		// Timeout or failure: preserve last confirmed snapshot untouched!
		rs.Status = resp.Status
		if rs.Status == "" {
			rs.Status = model.RefreshStatusFailed
		}
		rs.LastRunID = resp.RunID
		if resp.PreservedSnapshotID != "" {
			rs.LastConfirmedSnapshotID = resp.PreservedSnapshotID
		}
		if !resp.LastConfirmedAt.IsZero() {
			rs.LastConfirmedAt = resp.LastConfirmedAt
		}
		rs.FailureCode = resp.FailureCode
		rs.FailureReason = resp.FailureReason
		if rs.FailureReason == "" && bridgeErr != nil {
			rs.FailureReason = bridgeErr.Error()
		}
		card.localStateVersion++
		needSideSync = true
		c.state.mu.Unlock()
		c.mu.Lock()
		c.metrics.FailedResults++
		c.mu.Unlock()
	}

	if needSideSync && c.sideHost != nil {
		c.sideHost.SyncCardToSideView(cardKey, dark)
	}
	return bridgeErr
}

func ensureCardRefreshStateLocked(card *deepViewCardState) *DeepViewRefreshState {
	if card.refreshState == nil {
		card.refreshState = &DeepViewRefreshState{
			ModelTurns:               0,
			BackgroundPollingEnabled: false,
		}
	}
	return card.refreshState
}

func hideCardCachedDataLocked(card *deepViewCardState) {
	if card.resultSnapshot != nil {
		redacted := *card.resultSnapshot
		redacted.Status = model.SnapshotStatusRevoked
		redacted.ProjectedRows = nil
		redacted.SummaryMetrics = nil
		redacted.Objects = nil
		card.resultSnapshot = &redacted
	}
	card.rowObjectRefs = nil
	card.selectedRows = map[string]int{}
	card.selectedRowRefs = map[string]DeepViewRowRef{}
	if card.doc != nil && card.doc.Root != nil {
		clearDocTableRows(card.doc.Root)
	}
}

func clearDocTableRows(n *deepui.Node) {
	if n == nil {
		return
	}
	if n.Type == deepui.TypeTable {
		n.Rows = nil
	}
	for _, ch := range n.Children {
		clearDocTableRows(ch)
	}
}

// applySnapshotToCardTablesLocked updates ONLY the target bound DeepUI table
// (explicitly targeted via TargetTableID, or strictly requiring EVERY column
// key of the table to belong to snap.ApprovedFields so sibling static summary
// tables on the same card are never clobbered), preserving column layout,
// presentationRev, local filters, sort order, and user-edited controls.
func applySnapshotToCardTablesLocked(card *deepViewCardState, snap *model.GeneratedViewResultSnapshot) {
	if card == nil || snap == nil {
		return
	}
	if len(snap.Objects) > 0 {
		card.rowObjectRefs = make(map[int]model.GeneratedViewObjectRef, len(snap.Objects))
		for i, obj := range snap.Objects {
			card.rowObjectRefs[i] = obj
		}
	} else {
		card.rowObjectRefs = nil
	}
	if card.doc == nil || card.doc.Root == nil {
		return
	}
	approved := make(map[string]bool, len(snap.ApprovedFields))
	for _, f := range snap.ApprovedFields {
		approved[strings.TrimSpace(f)] = true
	}
	targetTableID := ""
	if card.refreshState != nil {
		targetTableID = strings.TrimSpace(card.refreshState.TargetTableID)
	}
	var walk func(n *deepui.Node)
	walk = func(n *deepui.Node) {
		if n == nil {
			return
		}
		if n.Type == deepui.TypeTable && len(n.Columns) > 0 {
			matchesTarget := false
			if targetTableID != "" {
				declName := ""
				if card.doc.DeclaredNames != nil {
					declName = strings.TrimSpace(card.doc.DeclaredNames[n])
				}
				matchesTarget = strings.TrimSpace(n.ID) == targetTableID || declName == targetTableID
			} else {
				// Require EVERY column key of a managed table to be in ApprovedFields
				// so sibling static tables (which carry non-projected summary columns)
				// are never clobbered.
				allColsApproved := true
				for _, col := range n.Columns {
					k := strings.TrimSpace(col.Key)
					if k == "" || !approved[k] {
						allColsApproved = false
						break
					}
				}
				matchesTarget = allColsApproved
			}
			if matchesTarget {
				nextRows := make([][]deepui.Cell, 0, len(snap.ProjectedRows))
				for _, rowMap := range snap.ProjectedRows {
					cells := make([]deepui.Cell, len(n.Columns))
					for ci, col := range n.Columns {
						key := strings.TrimSpace(col.Key)
						if pv, ok := rowMap[key]; ok {
							cells[ci] = deepui.Cell{Value: deepui.Prop{Lit: projectedToDeepUIValue(pv)}}
						} else {
							cells[ci] = deepui.Cell{Value: deepui.Prop{Lit: deepui.Value{Kind: deepui.ValNull}}}
						}
					}
					nextRows = append(nextRows, cells)
				}
				n.Rows = nextRows
			}
		}
		for _, ch := range n.Children {
			walk(ch)
		}
	}
	walk(card.doc.Root)
}

func projectedToDeepUIValue(pv model.ProjectedValue) deepui.Value {
	switch pv.Kind {
	case model.ProjectedValNumber:
		if pv.Num != nil {
			return deepui.Value{Kind: deepui.ValNumber, Num: *pv.Num}
		}
		return deepui.Value{Kind: deepui.ValNull}
	case model.ProjectedValString:
		return deepui.Value{Kind: deepui.ValString, Str: pv.Str}
	case model.ProjectedValBool:
		if pv.Bool != nil {
			return deepui.Value{Kind: deepui.ValBool, Bool: *pv.Bool}
		}
		return deepui.Value{Kind: deepui.ValNull}
	case model.ProjectedValList:
		items := make([]deepui.Value, len(pv.List))
		for i, el := range pv.List {
			items[i] = projectedToDeepUIValue(el)
		}
		return deepui.Value{Kind: deepui.ValList, List: items}
	default:
		return deepui.Value{Kind: deepui.ValNull}
	}
}
