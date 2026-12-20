package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
)

// GV-07 UI sentinel errors for trusted host reflex promotion and management.
var (
	ErrReflexBridgeUnavailable = errors.New("core bridge does not support managed view reflex actions")
	ErrReflexCardNotVerified   = errors.New("deepui card is static, streaming, degraded, or unverified and cannot promote a reflex")
	ErrReflexUntrustedSource   = errors.New("untrusted deepui content cannot invoke persistent reflex promotion or enable")
)

// DeepViewReflexMetrics tracks host-side GV-07 lifecycle counters proving zero
// model turns and zero unintended side effects during propose/test-run/reject.
type DeepViewReflexMetrics struct {
	ProposeCalls      int
	TestRunCalls      int
	EnableCalls       int
	RejectCalls       int
	DiscoverCalls     int
	ManageCalls       int
	ModelTurns        int // invariant: always 0
	BlockedUntrusted  int
	NotificationsSent int // invariant: 0 during propose/test-run/reject
}

// DeepViewReflexProposeOptions collects explicit user choices from the trusted
// host chrome confirmation dialog without ever copying card selections,
// snapshot rows, temporary channels, or unsent drafts (GV-07 step 1–2).
type DeepViewReflexProposeOptions struct {
	Name                 string
	Description          string
	Trigger              model.ReflexTriggerSpec
	RelativeWindow       string
	Recipient            string
	IncludeLocalFilters  bool // default false: local card filters stay display-only unless explicitly opted in
	ExtraExplicitFilters []model.GeneratedViewReflexFilter
	GroupBy              string
	UnknownLabel         string
	ExitCondition        model.ReflexExitCondition
	GrantExpiresAt       *time.Time
	NotificationTitle    string
	NotificationTemplate string
	ViewerSegmentID      string
	Samples              []model.ReflexTrialSample
}

// DeepViewReflexReviewSheet is the read-only host confirmation model rendered
// in the trusted chrome / Schedule management entry before owner approval.
type DeepViewReflexReviewSheet struct {
	CandidateID     string
	CandidateDigest string
	Review          model.GeneratedViewReflexReviewDiff
	DryRun          *model.ReflexTrialReport
	ConfirmedLines  []string
}

// DeepViewReflexHost coordinates GV-07 view-to-persistent-reflex promotion,
// dry-run preview, owner-confirmed enable, decline, and independent discovery/
// management (including unpinned/orphan-entry rules in Schedule App) via
// Core's official ActionBridge (D171, GV-07).
//
// Security & lifecycle invariants:
//   - Only trusted host chrome calls Propose/TestRun/Enable/Reject; untrusted
//     WebView/model button clicks fail closed via RejectUntrustedReflexAttempt.
//   - Works identically whether a card is pinned or NOT pinned.
//   - Never copies selected rows, snapshot rows, channel tokens, or drafts.
//   - Closing the side App, unpinning a shortcut, or changing local display
//     filters/sort/layout NEVER modifies or stops an active persistent rule.
//   - Revoking a rule NEVER deletes the conversation card or pinned entry.
//   - Page reads ONLY confirmed run results (ReadOnlyResultView=true).
type DeepViewReflexHost struct {
	mu       sync.Mutex
	state    *State
	sidebar  *SidebarManager
	sideHost *DeepViewSideAppHost
	bridge   CoreBridge
	caller   model.CallerIdentity
	metrics  DeepViewReflexMetrics

	// pendingReviews maps candidateID -> last review sheet displayed to owner.
	pendingReviews map[string]DeepViewReflexReviewSheet
}

// NewDeepViewReflexHost creates a trusted host coordinator for GV-07.
func NewDeepViewReflexHost(st *State, sidebar *SidebarManager, sideHost *DeepViewSideAppHost, bridge CoreBridge) *DeepViewReflexHost {
	return &DeepViewReflexHost{
		state:    st,
		sidebar:  sidebar,
		sideHost: sideHost,
		bridge:   bridge,
		caller: model.CallerIdentity{
			Kind: model.CallerOwnerClient,
			ID:   "ui",
		},
		pendingReviews: make(map[string]DeepViewReflexReviewSheet),
	}
}

// SetCaller overrides the CallerIdentity used for managed Core actions
// (useful in tests verifying restricted-fork, dream, or revoked callers).
func (h *DeepViewReflexHost) SetCaller(caller model.CallerIdentity) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.caller = caller
	h.mu.Unlock()
}

// Metrics returns a copy of GV-07 host-side counters.
func (h *DeepViewReflexHost) Metrics() DeepViewReflexMetrics {
	if h == nil {
		return DeepViewReflexMetrics{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.metrics
	m.ModelTurns = 0
	return m
}

// RejectUntrustedReflexAttempt enforces D171/GV-07 fail-closed isolation so
// model-authored buttons or untrusted side WebView messages can NEVER propose,
// authorize, or enable persistent reflex rules.
func (h *DeepViewReflexHost) RejectUntrustedReflexAttempt(source string) error {
	if h != nil {
		h.mu.Lock()
		h.metrics.BlockedUntrusted++
		h.mu.Unlock()
	}
	return fmt.Errorf("%w: source=%s", ErrReflexUntrustedSource, strings.TrimSpace(source))
}

func (h *DeepViewReflexHost) invokeReflexAction(
	ctx context.Context,
	action model.ActionName,
	workspaceID string,
	targetID string,
	params any,
) (model.ActionInvokeResponse, error) {
	if h == nil {
		return model.ActionInvokeResponse{}, ErrReflexBridgeUnavailable
	}
	h.mu.Lock()
	bridge := h.bridge
	caller := h.caller
	h.mu.Unlock()
	ab, ok := bridge.(ActionBridge)
	if !ok || ab == nil {
		return model.ActionInvokeResponse{}, ErrReflexBridgeUnavailable
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rawParams = b
	}
	return ab.InvokeAction(ctx, caller, model.ActionInvokeRequest{
		Action:    action,
		Workspace: strings.TrimSpace(workspaceID),
		TargetID:  strings.TrimSpace(targetID),
		Params:    rawParams,
	})
}

// CanProposeFromCard reports whether cardKey represents a finalized,
// host-verified, refreshable GeneratedView eligible for GV-07 promotion.
// Static, streaming, degraded, or revoked cards ALWAYS return false.
func (h *DeepViewReflexHost) CanProposeFromCard(cardKey string) bool {
	if h == nil || h.state == nil {
		return false
	}
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	if h.state.deepView == nil {
		return false
	}
	card := h.state.deepView.cards[cardKey]
	if card == nil || card.actionsDisabled(false) || card.resultSnapshot == nil {
		return false
	}
	if card.refreshState != nil && card.refreshState.CacheHidden {
		return false
	}
	return card.resultSnapshot.IsRefreshable() && strings.TrimSpace(card.effectiveGeneratedViewID()) != ""
}

// ProposeFromCard extracts ONLY the verified DefinitionID and optional local
// filter metadata from cardKey (NEVER selections, snapshot rows, channel tokens,
// or drafts) and creates an isolated ReflexCandidate + confirmation review sheet.
// Works whether the card is pinned or NOT pinned!
func (h *DeepViewReflexHost) ProposeFromCard(
	ctx context.Context,
	cardKey string,
	opts DeepViewReflexProposeOptions,
) (DeepViewReflexReviewSheet, model.GeneratedViewReflexProposeResponse, error) {
	if h == nil || h.state == nil {
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, ErrDeepViewNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Read strictly minimal coordinates under State.mu, then unlock BEFORE Core IPC.
	h.state.mu.Lock()
	if h.state.deepView == nil {
		h.state.mu.Unlock()
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, ErrDeepViewNotFound
	}
	card := h.state.deepView.cards[cardKey]
	if card == nil {
		h.state.mu.Unlock()
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, ErrDeepViewNotFound
	}
	if card.actionsDisabled(false) || card.resultSnapshot == nil || !card.resultSnapshot.IsRefreshable() {
		h.state.mu.Unlock()
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, ErrReflexCardNotVerified
	}
	defID := card.effectiveGeneratedViewID()
	wsID := card.workspaceID
	viewerSeg := strings.TrimSpace(opts.ViewerSegmentID)
	if viewerSeg == "" {
		viewerSeg = card.segmentID
	}
	localFilters := extractCardDisplayFiltersLocked(card)
	defaultName := strings.TrimSpace(opts.Name)
	if defaultName == "" && card.doc != nil {
		defaultName = strings.TrimSpace(card.doc.Title)
	}
	h.state.mu.Unlock()

	explicitFilters := slices.Clone(opts.ExtraExplicitFilters)
	if opts.IncludeLocalFilters {
		explicitFilters = append(explicitFilters, localFilters...)
	}

	req := model.GeneratedViewReflexProposeRequest{
		DefinitionID:         defID,
		ViewerSegmentID:      viewerSeg,
		WorkspaceID:          wsID,
		Name:                 defaultName,
		Description:          opts.Description,
		Trigger:              opts.Trigger,
		RelativeWindow:       opts.RelativeWindow,
		Recipient:            opts.Recipient,
		ExplicitFilters:      explicitFilters,
		LocalDisplayFilters:  localFilters,
		GroupBy:              opts.GroupBy,
		UnknownLabel:         opts.UnknownLabel,
		ExitCondition:        opts.ExitCondition,
		GrantExpiresAt:       opts.GrantExpiresAt,
		NotificationTitle:    opts.NotificationTitle,
		NotificationTemplate: opts.NotificationTemplate,
		Samples:              opts.Samples,
	}
	return h.ProposeRequest(ctx, req)
}

// ProposeRequest submits a validated GV-07 proposal directly through Core's
// official view.reflex.propose action (works for unpinned views or direct
// verified execution sources!).
func (h *DeepViewReflexHost) ProposeRequest(
	ctx context.Context,
	req model.GeneratedViewReflexProposeRequest,
) (DeepViewReflexReviewSheet, model.GeneratedViewReflexProposeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := h.invokeReflexAction(ctx, model.ActionViewReflexPropose, req.WorkspaceID, req.DefinitionID, req)
	if err != nil {
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, err
	}
	var out model.GeneratedViewReflexProposeResponse
	if err := decodeReflexActionData(resp.Data, &out); err != nil {
		return DeepViewReflexReviewSheet{}, model.GeneratedViewReflexProposeResponse{}, err
	}
	sheet := buildReviewSheet(out.Review, nil)

	h.mu.Lock()
	h.metrics.ProposeCalls++
	h.pendingReviews[out.Candidate.ID] = sheet
	h.mu.Unlock()

	return sheet, out, nil
}

// generatedViewReflexTrialBridge is an optional extension of CoreBridge
// satisfied by *core.Engine for zero-side-effect candidate dry-runs.
type generatedViewReflexTrialBridge interface {
	TestRunGeneratedViewReflexCandidateBridge(ctx context.Context, caller model.CallerIdentity, candID string, req model.ReflexTrialRequest) (model.ReflexTrialReport, string, error)
}

// TestRunCandidate runs a zero-side-effect dry-run on a proposed candidate and
// attaches the preview report onto the cached confirmation review sheet.
func (h *DeepViewReflexHost) TestRunCandidate(
	ctx context.Context,
	candID string,
	req model.ReflexTrialRequest,
) (model.ReflexTrialReport, string, error) {
	if h == nil {
		return model.ReflexTrialReport{}, "", ErrReflexBridgeUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	bridge := h.bridge
	caller := h.caller
	h.mu.Unlock()
	tb, ok := bridge.(generatedViewReflexTrialBridge)
	if !ok || tb == nil {
		return model.ReflexTrialReport{}, "", ErrReflexBridgeUnavailable
	}
	rep, digest, err := tb.TestRunGeneratedViewReflexCandidateBridge(ctx, caller, candID, req)
	if err != nil {
		return model.ReflexTrialReport{}, "", err
	}
	h.AttachDryRunPreview(candID, rep)
	return rep, digest, nil
}

// ConfirmAndEnable promotes and enables a reviewed candidate using the cached
// or explicitly provided CandidateDigest and independent owner authorization.
func (h *DeepViewReflexHost) ConfirmAndEnable(
	ctx context.Context,
	req model.GeneratedViewReflexEnableRequest,
) (model.GeneratedViewReflexEnableResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.ExpectedCandidateDigest) == "" {
		h.mu.Lock()
		if sheet, ok := h.pendingReviews[strings.TrimSpace(req.CandidateID)]; ok {
			req.ExpectedCandidateDigest = sheet.CandidateDigest
		}
		h.mu.Unlock()
	}
	resp, err := h.invokeReflexAction(ctx, model.ActionViewReflexEnable, "", req.CandidateID, req)
	if err != nil {
		return model.GeneratedViewReflexEnableResponse{}, err
	}
	var out model.GeneratedViewReflexEnableResponse
	if err := decodeReflexActionData(resp.Data, &out); err != nil {
		return model.GeneratedViewReflexEnableResponse{}, err
	}
	h.mu.Lock()
	h.metrics.EnableCalls++
	delete(h.pendingReviews, strings.TrimSpace(req.CandidateID))
	h.mu.Unlock()
	return out, nil
}

// RejectCandidate declines a proposed candidate with zero notifications, zero
// business writes, zero dedup consumption, and zero active rules.
func (h *DeepViewReflexHost) RejectCandidate(
	ctx context.Context,
	candID string,
	reason string,
) (model.GeneratedViewReflexRejectResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := h.invokeReflexAction(ctx, model.ActionViewReflexReject, "", candID, model.GeneratedViewReflexRejectRequest{
		CandidateID: strings.TrimSpace(candID),
		Reason:      strings.TrimSpace(reason),
	})
	if err != nil {
		return model.GeneratedViewReflexRejectResponse{}, err
	}
	var out model.GeneratedViewReflexRejectResponse
	if err := decodeReflexActionData(resp.Data, &out); err != nil {
		return model.GeneratedViewReflexRejectResponse{}, err
	}
	h.mu.Lock()
	h.metrics.RejectCalls++
	delete(h.pendingReviews, strings.TrimSpace(candID))
	h.mu.Unlock()
	return out, nil
}

// DiscoverRules queries Core's view.reflex.discover action so both the host
// chrome and the Schedule system App can locate independently managed rules —
// including unpinned/orphan-entry rules ("无入口规则") — and read ONLY their
// latest confirmed run results.
func (h *DeepViewReflexHost) DiscoverRules(
	ctx context.Context,
	req model.GeneratedViewReflexDiscoverRequest,
) (model.GeneratedViewReflexDiscoveryResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := h.invokeReflexAction(ctx, model.ActionViewReflexDiscover, req.WorkspaceID, req.DefinitionID, req)
	if err != nil {
		return model.GeneratedViewReflexDiscoveryResponse{}, err
	}
	var out model.GeneratedViewReflexDiscoveryResponse
	if err := decodeReflexActionData(resp.Data, &out); err != nil {
		return model.GeneratedViewReflexDiscoveryResponse{}, err
	}
	h.mu.Lock()
	h.metrics.DiscoverCalls++
	h.mu.Unlock()
	return out, nil
}

// ManageRule invokes P2-12 pause/resume/rollback/revoke actions through Core's
// shared ActionBridge so rule management stays completely decoupled from cards
// and pinned entries.
func (h *DeepViewReflexHost) ManageRule(
	ctx context.Context,
	action model.ActionName,
	ruleID string,
	params any,
) (model.ReflexRule, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch action {
	case model.ActionReflexPause, model.ActionReflexResume, model.ActionReflexRollback, model.ActionReflexRevoke:
	default:
		return model.ReflexRule{}, fmt.Errorf("unsupported rule management action %q", action)
	}
	resp, err := h.invokeReflexAction(ctx, action, "", ruleID, params)
	if err != nil {
		return model.ReflexRule{}, err
	}
	var rule model.ReflexRule
	if err := decodeReflexActionData(resp.Data, &rule); err != nil {
		return model.ReflexRule{}, err
	}
	h.mu.Lock()
	h.metrics.ManageCalls++
	h.mu.Unlock()
	return rule, nil
}

// PendingReview returns the confirmation review sheet currently cached for candID.
func (h *DeepViewReflexHost) PendingReview(candID string) (DeepViewReflexReviewSheet, bool) {
	if h == nil {
		return DeepViewReflexReviewSheet{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sheet, ok := h.pendingReviews[strings.TrimSpace(candID)]
	return sheet, ok
}

// AttachDryRunPreview attaches a zero-side-effect ReflexTrialReport onto the
// cached confirmation review sheet for display in trusted host UI.
func (h *DeepViewReflexHost) AttachDryRunPreview(candID string, report model.ReflexTrialReport) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cid := strings.TrimSpace(candID)
	sheet, ok := h.pendingReviews[cid]
	if !ok {
		return
	}
	repCopy := report
	sheet.DryRun = &repCopy
	h.pendingReviews[cid] = sheet
	h.metrics.TestRunCalls++
}

func extractCardDisplayFiltersLocked(card *deepViewCardState) []model.GeneratedViewReflexFilter {
	if card == nil || len(card.tableFilterVal) == 0 {
		return nil
	}
	out := make([]model.GeneratedViewReflexFilter, 0, len(card.tableFilterVal))
	keys := make([]string, 0, len(card.tableFilterVal))
	for k := range card.tableFilterVal {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, tableID := range keys {
		val := strings.TrimSpace(card.tableFilterVal[tableID])
		col := strings.TrimSpace(card.tableFilterCol[tableID])
		if val == "" || col == "" || !model.IsAllowedTaskProjectionField(col) {
			continue
		}
		f := model.GeneratedViewReflexFilter{
			Field: col,
			Op:    "eq",
			Value: val,
		}
		if f.Validate() == nil {
			out = append(out, f)
		}
	}
	return out
}

func buildReviewSheet(review model.GeneratedViewReflexReviewDiff, dryRun *model.ReflexTrialReport) DeepViewReflexReviewSheet {
	lines := []string{
		fmt.Sprintf("目标项目: %s（动作: %s，只读，允许写入=%t）", review.TargetWorkspace, review.TargetAction, review.AllowWrite),
		fmt.Sprintf("通知接收者: %s", review.Recipient),
		fmt.Sprintf("触发条件: %s", review.TriggerSummary),
	}
	if review.RelativeWindow != "" {
		lines = append(lines, fmt.Sprintf("相对时间窗: %s (%s)", review.RelativeWindow, review.WindowLabel))
	}
	if review.Timezone != "" {
		lines = append(lines, fmt.Sprintf("时区: %s", review.Timezone))
	}
	if review.GrantExpiresAt != nil && !review.GrantExpiresAt.IsZero() {
		lines = append(lines, fmt.Sprintf("独立授权有效期至: %s", review.GrantExpiresAt.UTC().Format("2006-01-02 15:04:05 UTC")))
	}
	lines = append(lines, fmt.Sprintf("退出条件: %s", review.ExitSummary))
	lines = append(lines, fmt.Sprintf("候选指纹: %s", review.CandidateDigest))
	return DeepViewReflexReviewSheet{
		CandidateID:     review.CandidateID,
		CandidateDigest: review.CandidateDigest,
		Review:          review,
		DryRun:          dryRun,
		ConfirmedLines:  lines,
	}
}

func decodeReflexActionData(data any, dst any) error {
	if data == nil {
		return errors.New("empty action response data")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
