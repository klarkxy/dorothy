package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
)

const (
	// DeepViewSideAppPrefix identifies expanded DeepUI side App panels in
	// SidebarManager. External pages are forbidden from claiming this prefix.
	DeepViewSideAppPrefix = "deepui:"

	// DeepViewSideAppOrigin is the host-controlled local origin used strictly
	// for rendered DeepUI side WebView templates (isolated from built-in system
	// Apps like dorothy-app://sys-settings and from external origins).
	DeepViewSideAppOrigin = "dorothy-app://deepui-view"

	// DefaultDeepViewChannelTTL bounds the validity window of a side DeepUI view
	// channel session before requiring host refresh/reopen (GV-03 step 2).
	DefaultDeepViewChannelTTL = 30 * time.Minute

	maxDeepViewMessageBytes = 16384
	maxDeepViewFilterBytes  = 256
	maxDeepViewAuditEntries = 256
)

// Sentinel errors returned by the GV-03 expanded DeepUI side App host.
var (
	ErrDeepViewNotFound         = errors.New("deepui card not found")
	ErrDeepViewNotExpandable    = errors.New("deepui card is streaming, aborted, or degraded and cannot be expanded")
	ErrDeepViewChannelExpired   = errors.New("deepui view channel expired")
	ErrDeepViewActionForbidden  = errors.New("action forbidden for generated deepui side view")
	ErrDeepViewInvalidControl   = errors.New("unknown or forged deepui control_id")
	ErrDeepViewOutOfBoundsField = errors.New("table column or field out of bounds")
	ErrDeepViewUnsafePayload    = errors.New("unsafe script, html, or ipc payload rejected")
	ErrDeepViewMessageTooLarge  = errors.New("deepui side view message exceeds maximum size")
)

// --- Side View Bootstrap, Wire Messages, Audit & Metrics ---

// DeepViewSideBootstrap carries the short-lived channel credentials and
// identity injected by Go into the controlled local DeepUI HTML template.
type DeepViewSideBootstrap struct {
	AppID           string  `json:"app_id"`
	ViewID          string  `json:"view_id"`
	Generation      uint64  `json:"generation"`
	Origin          string  `json:"origin"`
	ChannelToken    string  `json:"channel_token"`
	GeneratedViewID string  `json:"generated_view_id"`
	SnapshotID      string  `json:"snapshot_id"`
	PresentationRev int64   `json:"presentation_rev"`
	ExpiresAtUnixMs int64   `json:"expires_at_unix_ms"`
	Theme           string  `json:"theme"`
	Dark            bool    `json:"dark"`
	FontSize        int     `json:"font_size"`
	FontFamily      string  `json:"font_family"`
	ScrollY         float64 `json:"scroll_y"`
}

// DeepViewSideMessage is the strict closed-field JSON envelope accepted from an
// expanded DeepUI side WebView. Unknown JSON fields are rejected fail-closed.
type DeepViewSideMessage struct {
	Kind            string                `json:"kind"`
	ViewID          string                `json:"view_id"`
	Generation      uint64                `json:"generation"`
	Origin          string                `json:"origin"`
	ChannelToken    string                `json:"channel_token"`
	GeneratedViewID string                `json:"generated_view_id,omitempty"`
	SnapshotID      string                `json:"snapshot_id,omitempty"`
	ControlID       string                `json:"control_id,omitempty"`
	Value           *model.ProjectedValue `json:"value,omitempty"`
	TableID         string                `json:"table_id,omitempty"`
	ColumnKey       string                `json:"column_key,omitempty"`
	ColumnIndex     *int                  `json:"column_index,omitempty"`
	Query           string                `json:"query,omitempty"`
	Asc             *bool                 `json:"asc,omitempty"`
	RowID           string                `json:"row_id,omitempty"`
	RowIndex        *int                  `json:"row_index,omitempty"`
	ClearSelection  bool                  `json:"clear_selection,omitempty"`
	TabsID          string                `json:"tabs_id,omitempty"`
	TabIndex        *int                  `json:"tab_index,omitempty"`
	StepsID         string                `json:"steps_id,omitempty"`
	Expanded        *bool                 `json:"expanded,omitempty"`
	ScrollY         *float64              `json:"scroll_y,omitempty"`
}

// DeepViewSideReply is returned to the side WebView after Go validates and
// recomputes the local state. QueryCount and WokeAgent are always zero.
type DeepViewSideReply struct {
	OK           bool                        `json:"ok"`
	Kind         string                      `json:"kind,omitempty"`
	Error        string                      `json:"error,omitempty"`
	Projection   *DeepViewComputedProjection `json:"projection,omitempty"`
	DraftStaged  bool                        `json:"draft_staged,omitempty"`
	WokeAgent    bool                        `json:"woke_agent"`
	BusinessCall bool                        `json:"business_call"`
}

// DeepViewSideAuditEntry records accepted and rejected side-view messages
// without ever logging ChannelToken or credentials.
type DeepViewSideAuditEntry struct {
	Timestamp       time.Time
	ViewID          string
	AppID           string
	GeneratedViewID string
	Generation      uint64
	Origin          string
	Kind            string
	Target          string
	Allowed         bool
	Reason          string
}

// DeepViewSideMetrics tracks GV-03 counters for verifying zero-query expand,
// zero model wakes, bidirectional sync pushes, and fail-closed rejections.
type DeepViewSideMetrics struct {
	ExpandCount    int
	MessageCount   int
	RejectedCount  int
	SyncPushCount  int
	RevokedCount   int
	QueryCount     int // invariant: always 0 for GV-03 local view interactions
	ModelWakeCount int // invariant: always 0 for GV-03 local view interactions
}

type deepViewSideSession struct {
	appID              string
	cardKey            string
	workspaceID        string
	generatedViewID    string
	snapshotID         string
	presentationRev    int64
	viewID             string
	generation         uint64
	origin             string
	channelToken       string
	issuedAt           time.Time
	expiresAt          time.Time
	revoked            bool
	lastSyncedStateVer uint64
	lastSyncedPresRev  int64
	lastSyncedDark     bool
	lastSyncedFontSize int
}

// DeepViewSideAppHost coordinates expanding native DeepUI cards into the shared
// SidebarManager side WebView container with strict channel isolation, shared
// Go-side computation, and bidirectional local state sync (GV-03, D166–D167).
type DeepViewSideAppHost struct {
	mu           sync.Mutex
	state        *State
	sidebar      *SidebarManager
	sessionsByID map[string]*deepViewSideSession // keyed by viewID
	appToCardKey map[string]string               // keyed by appID ("deepui:<gvID>")
	ttl          time.Duration
	nowFn        func() time.Time
	metrics      DeepViewSideMetrics
	auditLog     []DeepViewSideAuditEntry
}

// NewDeepViewSideAppHost wires a DeepViewSideAppHost onto State and SidebarManager,
// subscribing to sidebar lifecycle events so close/reload/navigate/origin-change/crash
// revoke the view channel immediately (GV-03 step 3, GV-03-2).
func NewDeepViewSideAppHost(st *State, sidebar *SidebarManager) *DeepViewSideAppHost {
	h := &DeepViewSideAppHost{
		state:        st,
		sidebar:      sidebar,
		sessionsByID: make(map[string]*deepViewSideSession),
		appToCardKey: make(map[string]string),
		ttl:          DefaultDeepViewChannelTTL,
		nowFn:        time.Now,
	}
	if sidebar != nil {
		sidebar.AddLifecycleListener(func(event, viewID, appID string, epoch uint64) {
			h.handleViewLifecycle(event, viewID, appID, epoch)
		})
		sidebar.SetDeepViewHTMLRenderer(func(appID string, boot *SystemViewBootstrap, dark bool) string {
			return h.RenderHTMLForApp(appID, boot, dark)
		})
		sidebar.SetDeepViewMessageHandler(func(ctx context.Context, rawJSON string) (string, error) {
			return h.HandleMessage(ctx, rawJSON)
		})
	}
	return h
}

// SetNowFunc overrides the host clock for deterministic TTL expiry tests.
func (h *DeepViewSideAppHost) SetNowFunc(fn func() time.Time) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if fn != nil {
		h.nowFn = fn
	} else {
		h.nowFn = time.Now
	}
	h.mu.Unlock()
}

// SetChannelTTL configures the per-session validity window for tests.
func (h *DeepViewSideAppHost) SetChannelTTL(ttl time.Duration) {
	if h == nil || ttl <= 0 {
		return
	}
	h.mu.Lock()
	h.ttl = ttl
	h.mu.Unlock()
}

func (h *DeepViewSideAppHost) now() time.Time {
	h.mu.Lock()
	fn := h.nowFn
	h.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// Metrics returns a copy of the GV-03 side App host counters.
func (h *DeepViewSideAppHost) Metrics() DeepViewSideMetrics {
	if h == nil {
		return DeepViewSideMetrics{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.metrics
}

// AuditLog returns a copy of the DeepUI side App message audit trail.
func (h *DeepViewSideAppHost) AuditLog() []DeepViewSideAuditEntry {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]DeepViewSideAuditEntry, len(h.auditLog))
	copy(out, h.auditLog)
	return out
}

func (h *DeepViewSideAppHost) recordAudit(viewID, appID, gvID string, gen uint64, origin, kind, target string, allowed bool, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !allowed {
		h.metrics.RejectedCount++
	}
	entry := DeepViewSideAuditEntry{
		Timestamp:       h.nowLocked(),
		ViewID:          viewID,
		AppID:           appID,
		GeneratedViewID: gvID,
		Generation:      gen,
		Origin:          origin,
		Kind:            kind,
		Target:          target,
		Allowed:         allowed,
		Reason:          reason,
	}
	if len(h.auditLog) >= maxDeepViewAuditEntries {
		h.auditLog = append(h.auditLog[1:], entry)
	} else {
		h.auditLog = append(h.auditLog, entry)
	}
}

func (h *DeepViewSideAppHost) nowLocked() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *DeepViewSideAppHost) handleViewLifecycle(event, viewID, appID string, epoch uint64) {
	if strings.TrimSpace(viewID) == "" && !IsDeepViewSideAppID(appID) {
		return
	}
	switch event {
	case "close", "closed", "crash", "render_process_gone", "origin_changed":
		h.mu.Lock()
		if sess, ok := h.sessionsByID[viewID]; ok && sess != nil && !sess.revoked {
			sess.revoked = true
			sess.channelToken = ""
			h.metrics.RevokedCount++
		}
		delete(h.sessionsByID, viewID)
		if (event == "close" || event == "closed") && IsDeepViewSideAppID(appID) {
			delete(h.appToCardKey, appID)
		}
		h.mu.Unlock()
	case "refresh", "navigate":
		// RefreshApp renders HTML (registering the fresh session at the new NavEpoch)
		// BEFORE emitting the lifecycle "refresh" event for the same ViewID. Only
		// revoke sessions from strictly older generations so the newly registered
		// post-refresh session remains live for edits while stale tokens fail closed.
		h.mu.Lock()
		if sess, ok := h.sessionsByID[viewID]; ok && sess != nil && !sess.revoked {
			if epoch == 0 || sess.generation < epoch {
				sess.revoked = true
				sess.channelToken = ""
				h.metrics.RevokedCount++
				delete(h.sessionsByID, viewID)
			}
		}
		h.mu.Unlock()
	}
}

func (h *DeepViewSideAppHost) pruneExpiredSessionsLocked(now time.Time) {
	for vid, sess := range h.sessionsByID {
		if sess == nil || sess.revoked || (!sess.expiresAt.IsZero() && now.After(sess.expiresAt)) {
			delete(h.sessionsByID, vid)
		}
	}
}

// RevokeAll closes/revokes all active DeepUI side sessions (e.g., on Shutdown).
func (h *DeepViewSideAppHost) RevokeAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	for _, sess := range h.sessionsByID {
		if sess != nil && !sess.revoked {
			sess.revoked = true
			sess.channelToken = ""
			h.metrics.RevokedCount++
		}
	}
	h.mu.Unlock()
}

// RevokeWorkspace revokes all active DeepUI side sessions bound to workspaceID
// when the host switches workspaces (never acquires State.mu or SidebarManager.mu).
func (h *DeepViewSideAppHost) RevokeWorkspace(workspaceID string) int {
	if h == nil || strings.TrimSpace(workspaceID) == "" {
		return 0
	}
	normWS := normalizeDeepViewKeyPart(workspaceID, "default")
	revoked := 0
	h.mu.Lock()
	for _, sess := range h.sessionsByID {
		if sess != nil && !sess.revoked && sess.workspaceID == normWS {
			sess.revoked = true
			sess.channelToken = ""
			h.metrics.RevokedCount++
			revoked++
		}
	}
	h.mu.Unlock()
	return revoked
}

// ExpandCard expands an inline finalized DeepUI card into the SAME interactive
// side WebView App sharing its GeneratedViewID, SnapshotID, PresentationRev,
// and client-local filter/sort/selection state with ZERO new queries (GV-03-1).
func (h *DeepViewSideAppHost) ExpandCard(cardKey string, dark bool) (*SideAppSnapshot, error) {
	if h == nil || h.state == nil || h.sidebar == nil {
		return nil, ErrDeepViewNotFound
	}
	st := h.state

	// 1. Read card state and compute sanitized Go-side projection under State.mu,
	// then release State.mu before touching SidebarManager (lock order invariant!).
	st.mu.Lock()
	if st.deepView == nil {
		st.mu.Unlock()
		return nil, ErrDeepViewNotFound
	}
	card := st.deepView.cards[cardKey]
	if card == nil {
		st.mu.Unlock()
		return nil, ErrDeepViewNotFound
	}
	if card.actionsDisabled(false) || card.doc == nil || card.doc.Root == nil {
		st.mu.Unlock()
		return nil, ErrDeepViewNotExpandable
	}
	fontSize := model.ClampFontSize(st.config.FontSize)
	fontFamily := chatFontLabel(st.config.FontFamily)
	proj := ComputeDeepViewProjection(card, dark, fontSize, fontFamily)
	grantedObjects := collectCardGrantedObjects(card, proj.GeneratedViewID)
	cardWorkspaceID := card.workspaceID
	viewProj := st.sanitizedViewProjectionLocked()
	var firstSelected *DeepViewRowRef
	for _, tKey := range proj.TableOrder {
		if ref, ok := card.selectedRowRefs[tKey]; ok {
			cp := ref
			firstSelected = &cp
			break
		}
	}
	st.mu.Unlock()

	if proj.Degraded {
		return nil, ErrDeepViewNotExpandable
	}

	appID := DeepViewSideAppID(proj.GeneratedViewID)

	subtitle := fmt.Sprintf("%s · 数据时间 %s · v%d", humanizeDeepViewTrust(proj.TrustLevel), proj.ObservedAtLabel, proj.PresentationRev)
	desc := SideAppDescriptor{
		AppID:           appID,
		Title:           proj.Title,
		Subtitle:        subtitle,
		Trust:           AppTrustSystem, // host-controlled local template; gated away from SystemAppHost by LookupSystemAppSpec
		Origin:          DeepViewSideAppOrigin,
		ReadOnly:        true, // zero Core business mutations; local presentation controls go through isolated DeepViewSideAppHost
		DetailSummary:   FormatDeepViewCLIFallback(proj),
		GeneratedViewID: proj.GeneratedViewID,
		SnapshotID:      proj.SnapshotID,
		PresentationRev: proj.PresentationRev,
		DeepViewCardKey: cardKey,
		DataTrust:       proj.TrustLevel,
		ObservedAt:      proj.ObservedAt,
		// Strictly non-system actions: no config patch, no privileged action, no core write.
		AllowedActions: map[ViewAction]bool{
			ViewActionReadSnapshot: true,
			ViewActionSelectObject: true,
			ViewActionAttachDraft:  true,
		},
		GrantedObjects: grantedObjects,
	}

	h.mu.Lock()
	h.appToCardKey[appID] = cardKey
	h.mu.Unlock()

	snap, err := h.sidebar.OpenDeepViewApp(desc, viewProj, dark)
	if err != nil {
		return nil, err
	}

	// Register live session bound to the freshly minted/active SidebarManager ViewBinding.
	if snap != nil && snap.Status != ViewStatusDegraded && snap.ViewID != "" {
		if b, ok := h.sidebar.BindingForViewID(snap.ViewID); ok && !b.Revoked {
			now := h.now()
			h.mu.Lock()
			h.pruneExpiredSessionsLocked(now)
			ttl := h.ttl
			if ttl <= 0 {
				ttl = DefaultDeepViewChannelTTL
			}
			sess := h.sessionsByID[b.ViewID]
			if sess == nil || sess.generation != b.NavEpoch || sess.revoked {
				sess = &deepViewSideSession{
					appID:              appID,
					cardKey:            cardKey,
					workspaceID:        cardWorkspaceID,
					generatedViewID:    proj.GeneratedViewID,
					snapshotID:         proj.SnapshotID,
					presentationRev:    proj.PresentationRev,
					viewID:             b.ViewID,
					generation:         b.NavEpoch,
					origin:             b.Origin,
					channelToken:       b.ChannelToken,
					issuedAt:           now,
					expiresAt:          now.Add(ttl),
					lastSyncedStateVer: proj.LocalStateVersion,
					lastSyncedPresRev:  proj.PresentationRev,
					lastSyncedDark:     dark,
					lastSyncedFontSize: fontSize,
				}
				h.sessionsByID[b.ViewID] = sess
			} else {
				sess.presentationRev = proj.PresentationRev
				sess.lastSyncedStateVer = proj.LocalStateVersion
				sess.lastSyncedPresRev = proj.PresentationRev
				sess.lastSyncedDark = dark
				sess.lastSyncedFontSize = fontSize
			}
			h.metrics.ExpandCount++
			h.mu.Unlock()

			// Mirror any already-selected native row onto the side panel selection.
			if firstSelected != nil {
				_, _ = h.sidebar.SetPanelSelection(appID, firstSelected.RowID, firstSelected.Summary, firstSelected.RowID)
			}
		}
	} else {
		h.mu.Lock()
		h.metrics.ExpandCount++
		h.mu.Unlock()
	}

	return snap, nil
}

// RenderHTMLForApp produces the controlled offline HTML for a deepui:* panel.
func (h *DeepViewSideAppHost) RenderHTMLForApp(appID string, boot *SystemViewBootstrap, dark bool) string {
	if h == nil || h.state == nil || !IsDeepViewSideAppID(appID) {
		return ""
	}
	h.mu.Lock()
	cardKey := h.appToCardKey[appID]
	ttl := h.ttl
	if ttl <= 0 {
		ttl = DefaultDeepViewChannelTTL
	}
	now := h.nowLocked()
	h.mu.Unlock()
	if cardKey == "" {
		return ""
	}

	h.state.mu.Lock()
	var card *deepViewCardState
	cardWS := ""
	cardValid := false
	if h.state.deepView != nil {
		card = h.state.deepView.cards[cardKey]
		if card != nil {
			cardWS = card.workspaceID
			cardValid = !card.degraded && card.doc != nil && card.doc.Root != nil
		}
	}
	fontSize := model.ClampFontSize(h.state.config.FontSize)
	fontFamily := chatFontLabel(h.state.config.FontFamily)
	proj := ComputeDeepViewProjection(card, dark, fontSize, fontFamily)
	h.state.mu.Unlock()

	dvBoot := DeepViewSideBootstrap{
		AppID:           appID,
		Origin:          DeepViewSideAppOrigin,
		GeneratedViewID: proj.GeneratedViewID,
		SnapshotID:      proj.SnapshotID,
		PresentationRev: proj.PresentationRev,
		ExpiresAtUnixMs: now.Add(ttl).UnixMilli(),
		Theme:           proj.Theme,
		Dark:            dark,
		FontSize:        fontSize,
		FontFamily:      fontFamily,
	}
	if boot != nil {
		dvBoot.ViewID = boot.ViewID
		dvBoot.Generation = boot.NavEpoch
		if boot.Origin != "" {
			dvBoot.Origin = boot.Origin
		}
		dvBoot.ChannelToken = boot.ChannelToken
		dvBoot.ScrollY = boot.ScrollY
		// Only register an active session when the card is present and non-degraded.
		if cardValid && !proj.Degraded && boot.ViewID != "" && boot.ChannelToken != "" {
			h.mu.Lock()
			h.pruneExpiredSessionsLocked(now)
			h.sessionsByID[boot.ViewID] = &deepViewSideSession{
				appID:              appID,
				cardKey:            cardKey,
				workspaceID:        cardWS,
				generatedViewID:    proj.GeneratedViewID,
				snapshotID:         proj.SnapshotID,
				presentationRev:    proj.PresentationRev,
				viewID:             boot.ViewID,
				generation:         boot.NavEpoch,
				origin:             dvBoot.Origin,
				channelToken:       boot.ChannelToken,
				issuedAt:           now,
				expiresAt:          now.Add(ttl),
				lastSyncedStateVer: proj.LocalStateVersion,
				lastSyncedPresRev:  proj.PresentationRev,
				lastSyncedDark:     dark,
				lastSyncedFontSize: fontSize,
			}
			h.mu.Unlock()
		}
	}
	return RenderDeepViewSideAppHTML(proj, dvBoot, dark)
}

// SyncCardToSideView pushes an in-place Go-computed projection update to the
// mounted side WebView for cardKey without rotating NavEpoch, re-executing any
// query, or clobbering scroll/focus.
func (h *DeepViewSideAppHost) SyncCardToSideView(cardKey string, dark bool) bool {
	if h == nil || h.state == nil || h.sidebar == nil {
		return false
	}
	h.state.mu.Lock()
	if h.state.deepView == nil {
		h.state.mu.Unlock()
		return false
	}
	card := h.state.deepView.cards[cardKey]
	if card == nil {
		h.state.mu.Unlock()
		return false
	}
	fontSize := model.ClampFontSize(h.state.config.FontSize)
	fontFamily := chatFontLabel(h.state.config.FontFamily)
	proj := ComputeDeepViewProjection(card, dark, fontSize, fontFamily)
	grantedObjects := collectCardGrantedObjects(card, proj.GeneratedViewID)
	h.state.mu.Unlock()

	appID := DeepViewSideAppID(proj.GeneratedViewID)
	binding, ok := h.sidebar.BindingFor(appID)
	if !ok || binding.Revoked {
		return false
	}
	h.sidebar.UpdateDeepViewDescriptorMeta(appID, proj.Title, proj.PresentationRev, FormatDeepViewCLIFallback(proj), grantedObjects)

	projJSON, err := json.Marshal(proj)
	if err != nil {
		return false
	}
	script := fmt.Sprintf("(function(){ return typeof window.__dorothyDeepViewApplyUpdate === 'function' ? Boolean(window.__dorothyDeepViewApplyUpdate(%s)) : false; })()", string(projJSON))
	if _, err := h.sidebar.EvalView(binding.ViewID, binding.NavEpoch, binding.Origin, script); err != nil {
		return false
	}

	h.mu.Lock()
	if sess := h.sessionsByID[binding.ViewID]; sess != nil {
		sess.presentationRev = proj.PresentationRev
		sess.lastSyncedStateVer = proj.LocalStateVersion
		sess.lastSyncedPresRev = proj.PresentationRev
		sess.lastSyncedDark = dark
		sess.lastSyncedFontSize = fontSize
	}
	h.metrics.SyncPushCount++
	h.mu.Unlock()
	return true
}

// SyncIfDirty checks whether the currently open DeepUI side panel's backing
// card or appearance has changed since the last push and syncs in-place.
func (h *DeepViewSideAppHost) SyncIfDirty(dark bool, fontSize int) bool {
	if h == nil || h.state == nil || h.sidebar == nil {
		return false
	}
	sbSnap := h.sidebar.Snapshot()
	if sbSnap.ActivePanel == nil || !IsDeepViewSideAppID(sbSnap.ActivePanel.AppID) || sbSnap.ActivePanel.Status == ViewStatusDegraded {
		return false
	}
	viewID := sbSnap.ActivePanel.ViewID
	h.mu.Lock()
	sess := h.sessionsByID[viewID]
	if sess == nil || sess.revoked {
		h.mu.Unlock()
		return false
	}
	cardKey := sess.cardKey
	lastVer := sess.lastSyncedStateVer
	lastRev := sess.lastSyncedPresRev
	lastDark := sess.lastSyncedDark
	lastFont := sess.lastSyncedFontSize
	h.mu.Unlock()

	h.state.mu.Lock()
	var curVer uint64
	var curRev int64
	if h.state.deepView != nil {
		if card := h.state.deepView.cards[cardKey]; card != nil {
			curVer = card.localStateVersion
			curRev = card.effectivePresentationRev()
		}
	}
	h.state.mu.Unlock()

	if curVer != lastVer || curRev != lastRev || dark != lastDark || fontSize != lastFont {
		return h.SyncCardToSideView(cardKey, dark)
	}
	return false
}

// HandleMessage validates and processes a typed local interaction message from
// an expanded DeepUI side WebView. Enforces payload size, closed action set,
// live channel binding + generation + token + origin + TTL, control/column/row
// bounds, and safe text validation. Zero Core writes, queries, or model wakes.
func (h *DeepViewSideAppHost) HandleMessage(ctx context.Context, rawJSON string) (string, error) {
	_ = ctx
	encode := func(rep DeepViewSideReply, err error) (string, error) {
		if err != nil && rep.Error == "" {
			rep.Error = err.Error()
		}
		rep.WokeAgent = false
		rep.BusinessCall = false
		b, _ := json.Marshal(rep)
		return string(b), err
	}

	if h == nil || h.state == nil || h.sidebar == nil {
		return encode(DeepViewSideReply{OK: false}, ErrViewChannelRevoked)
	}
	if len(rawJSON) > maxDeepViewMessageBytes {
		h.recordAudit("", "", "", 0, "", "oversized", "", false, ErrDeepViewMessageTooLarge.Error())
		return encode(DeepViewSideReply{OK: false}, ErrDeepViewMessageTooLarge)
	}

	var msg DeepViewSideMessage
	dec := json.NewDecoder(bytes.NewReader([]byte(rawJSON)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&msg); err != nil {
		h.recordAudit("", "", "", 0, "", "malformed_json", "", false, err.Error())
		return encode(DeepViewSideReply{OK: false}, fmt.Errorf("%w: %v", ErrDeepViewActionForbidden, err))
	}

	kind := strings.TrimSpace(msg.Kind)
	switch kind {
	case "set_control", "set_table_filter", "set_table_sort", "select_row",
		"set_tab", "toggle_steps", "propose_draft", "sync_ui":
	default:
		h.recordAudit(msg.ViewID, "", msg.GeneratedViewID, msg.Generation, msg.Origin, kind, msg.ControlID, false, ErrDeepViewActionForbidden.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrDeepViewActionForbidden)
	}

	// Authenticate strictly against live SidebarManager ViewBinding + DeepViewSideSession.
	binding, exists := h.sidebar.BindingForViewID(msg.ViewID)
	if !exists || binding.Revoked || !IsDeepViewSideAppID(binding.AppID) {
		h.recordAudit(msg.ViewID, binding.AppID, msg.GeneratedViewID, msg.Generation, msg.Origin, kind, "", false, ErrViewChannelRevoked.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewChannelRevoked)
	}
	if msg.Generation == 0 || msg.Generation != binding.NavEpoch || !constantTimeTokenEqual(msg.ChannelToken, binding.ChannelToken) {
		h.recordAudit(msg.ViewID, binding.AppID, msg.GeneratedViewID, msg.Generation, msg.Origin, kind, "", false, ErrViewChannelRevoked.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewChannelRevoked)
	}
	normOrigin, okOrig := NormalizeOrigin(msg.Origin)
	if !okOrig || normOrigin != binding.Origin || normOrigin != DeepViewSideAppOrigin {
		h.recordAudit(msg.ViewID, binding.AppID, msg.GeneratedViewID, msg.Generation, msg.Origin, kind, "", false, ErrViewOriginMismatch.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewOriginMismatch)
	}

	now := h.now()
	h.mu.Lock()
	sess := h.sessionsByID[msg.ViewID]
	if sess == nil || sess.revoked || sess.generation != binding.NavEpoch || !constantTimeTokenEqual(sess.channelToken, binding.ChannelToken) {
		h.mu.Unlock()
		h.recordAudit(msg.ViewID, binding.AppID, msg.GeneratedViewID, msg.Generation, normOrigin, kind, "", false, ErrViewChannelRevoked.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewChannelRevoked)
	}
	if !sess.expiresAt.IsZero() && now.After(sess.expiresAt) {
		sess.revoked = true
		sess.channelToken = ""
		h.metrics.RevokedCount++
		delete(h.sessionsByID, msg.ViewID)
		h.mu.Unlock()
		h.recordAudit(msg.ViewID, binding.AppID, sess.generatedViewID, msg.Generation, normOrigin, kind, "", false, ErrDeepViewChannelExpired.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrDeepViewChannelExpired)
	}
	if msg.GeneratedViewID != "" && msg.GeneratedViewID != sess.generatedViewID {
		h.mu.Unlock()
		h.recordAudit(msg.ViewID, binding.AppID, msg.GeneratedViewID, msg.Generation, normOrigin, kind, "", false, ErrViewObjectForbidden.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewObjectForbidden)
	}
	if msg.SnapshotID != "" && msg.SnapshotID != sess.snapshotID {
		h.mu.Unlock()
		h.recordAudit(msg.ViewID, binding.AppID, sess.generatedViewID, msg.Generation, normOrigin, kind, "", false, ErrViewObjectForbidden.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrViewObjectForbidden)
	}
	cardKey := sess.cardKey
	appID := sess.appID
	gvID := sess.generatedViewID
	h.mu.Unlock()

	if kind == "sync_ui" {
		if msg.ScrollY != nil && !math.IsNaN(*msg.ScrollY) && !math.IsInf(*msg.ScrollY, 0) {
			_ = h.sidebar.SetPanelScroll(appID, *msg.ScrollY)
		}
		h.mu.Lock()
		h.metrics.MessageCount++
		h.mu.Unlock()
		h.recordAudit(msg.ViewID, appID, gvID, msg.Generation, normOrigin, kind, "", true, "ok")
		return encode(DeepViewSideReply{OK: true, Kind: kind}, nil)
	}

	// Apply validated local state mutation under State.mu and recompute projection.
	var (
		updatedProj     DeepViewComputedProjection
		targetLabel     string
		selectionUpdate *DeepViewRowRef
		clearSelection  bool
		draftStaged     bool
		applyErr        error
	)

	h.state.mu.Lock()
	card := (*deepViewCardState)(nil)
	if h.state.deepView != nil {
		card = h.state.deepView.cards[cardKey]
	}
	if card == nil || card.doc == nil || card.doc.Root == nil || card.degraded {
		h.state.mu.Unlock()
		h.recordAudit(msg.ViewID, appID, gvID, msg.Generation, normOrigin, kind, "", false, ErrDeepViewNotFound.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, ErrDeepViewNotFound)
	}

	dark := strings.EqualFold(strings.TrimSpace(h.state.config.Theme), "dark")
	if strings.EqualFold(strings.TrimSpace(h.state.config.Theme), "system") {
		dark = h.state.lastSystemDark
	}
	fontSize := model.ClampFontSize(h.state.config.FontSize)
	fontFamily := chatFontLabel(h.state.config.FontFamily)

	switch kind {
	case "set_control":
		targetLabel = strings.TrimSpace(msg.ControlID)
		applyErr = applyValidatedControlMessage(card, targetLabel, msg.Value)

	case "set_table_filter":
		targetLabel = strings.TrimSpace(msg.TableID)
		applyErr = applyValidatedTableFilter(card, targetLabel, msg.ColumnKey, msg.Query)

	case "set_table_sort":
		targetLabel = strings.TrimSpace(msg.TableID)
		applyErr = applyValidatedTableSort(card, targetLabel, msg.ColumnKey, msg.ColumnIndex, msg.Asc)

	case "select_row":
		targetLabel = strings.TrimSpace(msg.TableID)
		selectionUpdate, clearSelection, applyErr = applyValidatedRowSelect(card, targetLabel, msg.RowID, msg.RowIndex, msg.ClearSelection, binding.GrantedObjects, true)

	case "set_tab":
		targetLabel = strings.TrimSpace(msg.TabsID)
		applyErr = applyValidatedTabSelect(card, targetLabel, msg.TabIndex)

	case "toggle_steps":
		targetLabel = strings.TrimSpace(msg.StepsID)
		applyErr = applyValidatedStepsToggle(card, targetLabel, msg.Expanded)

	case "propose_draft":
		targetLabel = strings.TrimSpace(msg.TableID)
		if targetLabel == "" {
			targetLabel = strings.TrimSpace(msg.ControlID)
		}
		var prop *DeepViewDraftProposal
		prop, applyErr = buildValidatedDraftProposal(card, msg)
		if applyErr == nil && prop != nil {
			h.state.applyDeepViewDraftProposalLocked(*prop)
			draftStaged = true
		}
	}

	if applyErr == nil {
		updatedProj = ComputeDeepViewProjection(card, dark, fontSize, fontFamily)
	}
	h.state.mu.Unlock()

	if applyErr != nil {
		h.recordAudit(msg.ViewID, appID, gvID, msg.Generation, normOrigin, kind, targetLabel, false, applyErr.Error())
		return encode(DeepViewSideReply{OK: false, Kind: kind}, applyErr)
	}

	// Sync sidebar selection and notify UI without holding State.mu.
	if clearSelection {
		h.sidebar.ClearPanelSelection(appID)
	} else if selectionUpdate != nil {
		_, _ = h.sidebar.SetPanelSelection(appID, selectionUpdate.RowID, selectionUpdate.Summary, selectionUpdate.RowID)
	}
	h.sidebar.UpdateDeepViewDescriptorMeta(appID, updatedProj.Title, updatedProj.PresentationRev, FormatDeepViewCLIFallback(updatedProj), nil)

	h.mu.Lock()
	if curSess := h.sessionsByID[msg.ViewID]; curSess != nil {
		curSess.lastSyncedStateVer = updatedProj.LocalStateVersion
		curSess.lastSyncedPresRev = updatedProj.PresentationRev
		curSess.lastSyncedDark = dark
		curSess.lastSyncedFontSize = fontSize
	}
	h.metrics.MessageCount++
	h.mu.Unlock()

	h.recordAudit(msg.ViewID, appID, gvID, msg.Generation, normOrigin, kind, targetLabel, true, "ok")
	h.sidebar.notifyInvalidate()

	return encode(DeepViewSideReply{
		OK:          true,
		Kind:        kind,
		Projection:  &updatedProj,
		DraftStaged: draftStaged,
	}, nil)
}
