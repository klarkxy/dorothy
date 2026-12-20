package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"dorothy/internal/persona"
)

// Sentinel errors returned by the optional App Context coordinator (P2-19).
var (
	ErrAppContextNotFound          = errors.New("frozen app context target not found")
	ErrAppContextReleased          = errors.New("frozen app context target already released")
	ErrAppContextTargetInvalidated = errors.New("frozen app context target invalidated by close, reload, or switch")
	ErrAppContextTimeout           = errors.New("app context query timed out")
	ErrAppContextCallerForbidden   = errors.New("app context is restricted to the active master main turn")
	ErrAppContextStale             = errors.New("app context object or revision no longer matches frozen target")
	ErrAppContextUnavailable       = errors.New("optional app context provider unavailable")
	ErrTimelineTimecodeUnavailable = errors.New("verified timecode unavailable without authorized tool or app context")
)

const (
	defaultAppContextTimeout  = 1500 * time.Millisecond
	defaultMaxExcerptBytes    = 16 * 1024
	maxSourceTagBytes         = 256
	maxAppContextAuditEntries = 256
)

var (
	secretBearerRe   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	secretOwnerEnvRe = regexp.MustCompile(`(?i)\bDORO_OWNER_TOKEN\s*=\s*[^\s"']+`)
	secretKeyAssignRe = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|secret|password)\s*[:=]\s*["']?[^\s"',;]{6,}["']?`)
	secretPrefixRe   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})`)
)

// AppContextRequirement classifies the minimum observation/context layer needed
// for a master turn so Dorothy always prefers references and universal
// observation before invoking optional App Context (app-context.md §1, V2-22, V2-23).
type AppContextRequirement string

const (
	AppContextNeedNone               AppContextRequirement = "none"
	AppContextNeedReferenceOnly      AppContextRequirement = "reference_only"
	AppContextNeedUniversalSelection AppContextRequirement = "universal_selection"
	AppContextNeedBusinessRevision   AppContextRequirement = "business_revision"
	AppContextNeedTimelineTimecode   AppContextRequirement = "timeline_timecode"
)

// ContextCallerScope enforces that transient App Context is only accessible
// to the active master main turn and never leaked to Dream, memory persistence,
// reflex rules, or delegated background segments (app-context.md §4.5).
type ContextCallerScope string

const (
	ContextCallerMainTurn       ContextCallerScope = "main_turn"
	ContextCallerBackgroundTask ContextCallerScope = "background_task"
	ContextCallerDream          ContextCallerScope = "dream"
	ContextCallerReflex         ContextCallerScope = "reflex"
)

// TimelineTimecodeInfo holds verified timecode/clip metadata obtained strictly
// from an authorized timecode tool or optional App Context — never guessed from
// a static screenshot (V2-32).
type TimelineTimecodeInfo struct {
	PlayheadMS            int64  `json:"playhead_ms"`
	RangeStartMS          int64  `json:"range_start_ms,omitempty"`
	RangeEndMS            int64  `json:"range_end_ms,omitempty"`
	ClipID                string `json:"clip_id,omitempty"`
	FPS                   string `json:"fps,omitempty"`
	Source                string `json:"source"` // "tool" or "app_context"
	ExactTimecodeVerified bool   `json:"exact_timecode_verified"`
	MotionAudioVerified   bool   `json:"motion_audio_verified"`
}

// TimecodeQueryRequest is passed to an authorized read-only timecode tool for
// Canvas/video timeline inspection (V2-32).
type TimecodeQueryRequest struct {
	ViewID   string
	AppID    string
	Origin   string
	ObjectID string
}

// TimecodeToolFunc represents an explicitly authorized read-only business tool
// capable of reporting exact timeline timecodes and optional clip media info.
type TimecodeToolFunc func(ctx context.Context, req TimecodeQueryRequest) (TimelineTimecodeInfo, error)

// FreezeTargetRequest describes a send-time target freeze attempt (app-context.md §4).
type FreezeTargetRequest struct {
	RequestID        string
	MessageText      string
	Source           MessageTriggerSource
	Caller           ContextCallerScope
	Need             AppContextRequirement
	ExplicitQuote    *ViewSelectionRef
	BindToActiveView bool
	AutoDetectDeixis bool
	Timeout          time.Duration
}

// FrozenAppTarget is the transient, request-scoped anchor frozen at send time.
// It pins the exact view, navigation epoch, origin, business object, and
// revision so switching tabs/documents while queued never drifts the target
// (V2-17, V2-18, V2-26). It is strictly ephemeral and never persisted to memory.
type FrozenAppTarget struct {
	RequestID         string
	FrozenAt          time.Time
	Need              AppContextRequirement
	PinnedTarget      *PinnedObservationTarget
	ViewID            string
	AppID             string
	NavEpoch          uint64
	Origin            string
	Trust             AppTrustLevel
	SourceLabel       string
	ObjectID          string
	SavedRevision     string
	DraftRevision     string
	Dirty             bool
	SelectionAnchor   string
	Timecode          *TimelineTimecodeInfo
	ProviderUsed      bool
	UniversalFallback bool
	LimitationNote    string

	// Lifecycle flags (transient; never persisted).
	Ephemeral         bool
	ViewInvalidated   bool
	InvalidatedReason string
	Released          bool
}

// Clone returns a deep copy of the frozen target safe to read outside locks.
func (f *FrozenAppTarget) Clone() *FrozenAppTarget {
	if f == nil {
		return nil
	}
	cp := *f
	if f.PinnedTarget != nil {
		cp.PinnedTarget = clonePinnedTarget(f.PinnedTarget)
	}
	if f.Timecode != nil {
		tc := *f.Timecode
		cp.Timecode = &tc
	}
	return &cp
}

// AllowInMemoryOrDream reports whether a FrozenAppTarget may be persisted into
// long-term memory/cognitions or forwarded to Dream. By design (app-context.md §4.5),
// transient App Context is ALWAYS excluded.
func (f *FrozenAppTarget) AllowInMemoryOrDream() bool { return false }

// AllowInBackgroundDelegation reports whether a FrozenAppTarget may be
// automatically forwarded to background sub-segments/tasks. Always false.
func (f *FrozenAppTarget) AllowInBackgroundDelegation() bool { return false }

// ReadSegmentOptions controls on-demand retrieval of the frozen target's excerpt.
type ReadSegmentOptions struct {
	Caller             ContextCallerScope
	NeedExcerpt        bool
	AllowUniversalOnly bool
	MaxBytes           int
	Timeout            time.Duration
}

// FencedAppContextExcerpt is the sanitized, D41-fenced read result handed to
// the model for a single turn. Page text is strictly wrapped with a random-nonce
// untrusted fence so it cannot spoof master instructions or leak secrets (V2-18).
type FencedAppContextExcerpt struct {
	RequestID         string
	ViewID            string
	AppID             string
	NavEpoch          uint64
	Origin            string
	Trust             AppTrustLevel
	ObjectID          string
	DraftRevision     string
	SavedRevision     string
	Dirty             bool
	SelectionAnchor   string
	ModeUsed          string // "reference_only" | "universal_observe" | "app_context"
	Truncated         bool
	RedactedSecrets   bool
	RawExcerpt        string // sanitized, redacted excerpt (never contains credentials)
	FencedForModel    string // D41 random-nonce <external-content-... trust="untrusted">
	LimitationNote    string
}

// TimelineObserveRequest requests on-demand inspection of a self-drawn Canvas
// timeline view (V2-32).
type TimelineObserveRequest struct {
	Caller                ContextCallerScope
	Agent                 AgentCapabilities
	IncludeVisualPosition bool
	TargetNodeID          string
	ExplicitLogicalRect   *RectF
	Timeout               time.Duration
}

// TimelineObserveResult separates visual layout positioning (optional local
// screenshot) from verified timecode and verified motion/audio facts (V2-32).
type TimelineObserveResult struct {
	RequestID             string
	ViewID                string
	NavEpoch              uint64
	ObjectID              string
	VisualPositionOnly    bool
	Screenshot            *ScreenshotRef
	Timecode              *TimelineTimecodeInfo
	ExactTimecodeVerified bool
	MotionAudioVerified   bool
	LimitationNote        string
}

// AppContextMetrics records call counts so tests can prove zero polling, zero
// local-edit reporting, minimal observation selection, and zero background wakes
// (V2-22, V2-23, V2-26, V2-32).
type AppContextMetrics struct {
	FreezeAttempts          int
	FreezeSucceeded         int
	ContextSummaryQueries   int
	ContextSelectionQueries int
	UniversalFocusReads     int
	ReferenceOnlyStops      int
	TimecodeToolQueries     int
	ScreenshotsTaken        int
	TimeoutFailures         int
	InvalidatedRejections   int
	BackgroundSkipped       int
	UnrelatedSkipped        int
	ReleasedCount           int
	LocalEditEventsReported int // invariant: always 0 (V2-22)
	BackgroundPolls         int // invariant: always 0 (V2-22)
	WakesTriggered          int // invariant: always 0
}

// AppContextAuditEntry records non-secret telemetry for freeze/read/release steps.
type AppContextAuditEntry struct {
	Timestamp time.Time
	RequestID string
	ViewID    string
	ObjectID  string
	Action    string
	Allowed   bool
	Reason    string
}

// AppContextCoordinatorOptions wires P2-19 optional App Context cleanly onto
// P2-14 SidebarManager, P2-18 WebViewObserver, and P2-17 TSBridgeHost.
type AppContextCoordinatorOptions struct {
	Sidebar      *SidebarManager
	Observer     *WebViewObserver
	TSBridge     *TSBridgeHost
	TimecodeTool TimecodeToolFunc
	Timeout      time.Duration
	MaxBytes     int
	Now          func() time.Time
}

// AppContextCoordinator layers optional structured App Context on top of P2-18
// universal WebView observation and P2-17 TS Bridge without background polling
// or cross-view leakage.
// Lock invariant: never holds c.mu across calls to Sidebar, Observer, TSBridge,
// or TimecodeTool.
type AppContextCoordinator struct {
	mu           sync.Mutex
	sidebar      *SidebarManager
	observer     *WebViewObserver
	tsBridge     *TSBridgeHost
	timecodeTool TimecodeToolFunc
	timeout      time.Duration
	maxBytes     int
	nowFn        func() time.Time

	frozen  map[string]*FrozenAppTarget
	metrics AppContextMetrics
	audit   []AppContextAuditEntry
}

// NewAppContextCoordinator constructs an AppContextCoordinator and subscribes to
// SidebarManager lifecycle events so close/reload/origin-change/crash events
// immediately invalidate bound targets.
func NewAppContextCoordinator(opts AppContextCoordinatorOptions) *AppContextCoordinator {
	obs := opts.Observer
	if obs == nil && opts.Sidebar != nil {
		obs = opts.Sidebar.Observer()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultAppContextTimeout
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxExcerptBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	c := &AppContextCoordinator{
		sidebar:      opts.Sidebar,
		observer:     obs,
		tsBridge:     opts.TSBridge,
		timecodeTool: opts.TimecodeTool,
		timeout:      timeout,
		maxBytes:     maxBytes,
		nowFn:        nowFn,
		frozen:       make(map[string]*FrozenAppTarget),
	}
	if opts.Sidebar != nil {
		opts.Sidebar.AddLifecycleListener(c.onSidebarLifecycle)
	}
	return c
}

// SetTimecodeTool sets or clears the authorized read-only timecode tool (V2-32).
func (c *AppContextCoordinator) SetTimecodeTool(fn TimecodeToolFunc) {
	c.mu.Lock()
	c.timecodeTool = fn
	c.mu.Unlock()
}

func (c *AppContextCoordinator) now() time.Time {
	c.mu.Lock()
	fn := c.nowFn
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (c *AppContextCoordinator) onSidebarLifecycle(event, viewID, _ string, _ uint64) {
	switch event {
	case "close", "refresh", "origin_changed", "navigate", "crash", "close_all":
	default:
		return
	}
	c.mu.Lock()
	for _, f := range c.frozen {
		if f.Released {
			continue
		}
		if event == "close_all" || f.ViewID == viewID {
			f.ViewInvalidated = true
			f.InvalidatedReason = event
		}
	}
	c.mu.Unlock()
}

// FreezeTargetForRequest freezes the active/quoted view target at send time.
//   - Non-master triggers (background completion, reminders, idle) return (nil, nil) with 0 reads (V2-22, V2-26).
//   - Unrelated chitchat returns (nil, nil) with 0 reads (V2-22).
//   - Reference-only & universal-selection requests NEVER call `context.provide` (V2-23).
//   - Business-revision / timeline requests invoke `context.provide` on demand with a short timeout
//     and gracefully degrade to universal observation when the app has no provider (app-context.md §1, §6).
func (c *AppContextCoordinator) FreezeTargetForRequest(ctx context.Context, req FreezeTargetRequest) (*FrozenAppTarget, error) {
	if req.Caller != "" && req.Caller != ContextCallerMainTurn {
		c.recordAudit(req.RequestID, "", "", "freeze_target", false, ErrAppContextCallerForbidden.Error())
		return nil, ErrAppContextCallerForbidden
	}
	if req.Source != "" && req.Source != TriggerMasterMessage {
		c.mu.Lock()
		c.metrics.BackgroundSkipped++
		c.mu.Unlock()
		return nil, nil
	}

	c.mu.Lock()
	c.metrics.FreezeAttempts++
	timeout := c.timeout
	if req.Timeout > 0 {
		timeout = req.Timeout
	}
	timecodeTool := c.timecodeTool
	c.mu.Unlock()

	if req.Need == AppContextNeedNone && req.ExplicitQuote == nil && !req.BindToActiveView && !req.AutoDetectDeixis {
		c.mu.Lock()
		c.metrics.UnrelatedSkipped++
		c.mu.Unlock()
		return nil, nil
	}
	if c.observer == nil || c.sidebar == nil {
		return nil, ErrAppContextUnavailable
	}

	pinned, err := c.observer.PrepareMessageBinding(MessageBindOptions{
		RequestID:        req.RequestID,
		MessageText:      req.MessageText,
		Source:           TriggerMasterMessage,
		ExplicitQuote:    req.ExplicitQuote,
		BindToActiveView: req.BindToActiveView || (req.Need != "" && req.Need != AppContextNeedNone),
		AutoDetectDeixis: req.AutoDetectDeixis,
	})
	if err != nil {
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		c.recordAudit(req.RequestID, "", "", "freeze_target", false, err.Error())
		return nil, err
	}
	if pinned == nil {
		c.mu.Lock()
		c.metrics.UnrelatedSkipped++
		c.mu.Unlock()
		return nil, nil
	}

	target := &FrozenAppTarget{
		RequestID:       pinned.RequestID,
		FrozenAt:        c.now(),
		Need:            req.Need,
		PinnedTarget:    pinned,
		ViewID:          pinned.ViewID,
		AppID:           pinned.AppID,
		NavEpoch:        pinned.NavEpoch,
		Origin:          pinned.Origin,
		Trust:           pinned.Trust,
		SourceLabel:     pinned.SourceLabel,
		ObjectID:        pinned.ObjectID,
		DraftRevision:   pinned.DocumentRevision,
		SelectionAnchor: firstNonEmpty(pinned.RangeLabel, pinned.NodeID),
		Ephemeral:       true,
	}

	explicitQuoteObj := ""
	if req.ExplicitQuote != nil {
		explicitQuoteObj = strings.TrimSpace(req.ExplicitQuote.ObjectID)
	}
	expectedObj := firstNonEmpty(explicitQuoteObj, strings.TrimSpace(pinned.ObjectID))

	// Reference-only and universal-selection modes strictly skip optional App Context (V2-23),
	// while still enforcing live view binding and fail-closed object allowlists.
	if req.Need == AppContextNeedReferenceOnly || req.Need == AppContextNeedUniversalSelection || req.Need == "" {
		liveBinding, err := c.verifyLiveBindingWithCopy(pinned.ViewID, pinned.NavEpoch, pinned.Origin)
		if err != nil {
			c.observer.ReleaseRequest(pinned.RequestID)
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_target", false, err.Error())
			return nil, err
		}
		if err := c.checkObjectAllowlists(liveBinding, target.ObjectID); err != nil {
			c.observer.ReleaseRequest(pinned.RequestID)
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			c.recordAudit(pinned.RequestID, pinned.ViewID, target.ObjectID, "freeze_target", false, ErrViewObjectForbidden.Error())
			return nil, err
		}
		if req.Need == AppContextNeedReferenceOnly {
			c.mu.Lock()
			c.metrics.ReferenceOnlyStops++
			c.mu.Unlock()
		}
		c.storeFrozen(target)
		c.recordAudit(target.RequestID, target.ViewID, target.ObjectID, "freeze_target", true, "universal_or_reference")
		return target.Clone(), nil
	}

	// On-demand optional App Context query for business revision or timeline timecode.
	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hasProvider := c.tsBridge != nil && c.tsBridge.HasActiveContextProvider(pinned.ViewID)
	if hasProvider {
		c.mu.Lock()
		c.metrics.ContextSummaryQueries++
		c.mu.Unlock()

		qRes, status, qErr := c.tsBridge.QueryViewContext(qCtx, pinned.ViewID, ContextQueryRequest{
			Kind:      ContextQuerySummary,
			Object:    pinned.ObjectID,
			Revision:  pinned.DocumentRevision,
			Selection: pinned.RangeLabel,
		})
		if status == BridgeStatusTimeout || errors.Is(qErr, context.DeadlineExceeded) {
			c.observer.ReleaseRequest(pinned.RequestID)
			c.mu.Lock()
			c.metrics.TimeoutFailures++
			c.mu.Unlock()
			c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_summary", false, "timeout")
			return nil, fmt.Errorf("%w: 查询当前视图上下文超时，请重新选择或手动附加", ErrAppContextTimeout)
		}
		if errors.Is(qErr, ErrViewObjectForbidden) {
			c.observer.ReleaseRequest(pinned.RequestID)
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_summary", false, ErrViewObjectForbidden.Error())
			return nil, qErr
		}
		if status == BridgeStatusStaleTarget || status == BridgeStatusDenied || errors.Is(qErr, ErrViewChannelRevoked) {
			c.observer.ReleaseRequest(pinned.RequestID)
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_summary", false, "stale_or_revoked")
			return nil, fmt.Errorf("%w: 目标视图在固定前已变化或关闭，请重新选择", ErrAppContextTargetInvalidated)
		}
		if qErr == nil && status == BridgeStatusOK {
			// Verify live view binding did not close, reload, or change origin during the query,
			// and fail-closed on cross-object drift, empty object, or ungranted objects.
			liveBinding, err := c.verifyLiveBindingWithCopy(pinned.ViewID, pinned.NavEpoch, pinned.Origin)
			if err != nil {
				c.observer.ReleaseRequest(pinned.RequestID)
				c.mu.Lock()
				c.metrics.InvalidatedRejections++
				c.mu.Unlock()
				c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_summary", false, err.Error())
				return nil, err
			}
			respObj := strings.TrimSpace(qRes.Object)
			// Guard against silent cross-object drift (including empty respObj) whenever an
			// explicit quote or pinned local focus already anchored a specific object.
			if expectedObj != "" && respObj != expectedObj {
				c.observer.ReleaseRequest(pinned.RequestID)
				c.mu.Lock()
				c.metrics.InvalidatedRejections++
				c.mu.Unlock()
				c.recordAudit(pinned.RequestID, pinned.ViewID, respObj, "freeze_summary", false, "pinned_object_mismatch")
				return nil, fmt.Errorf("%w: 视图当前对象 (%s) 与已固定对象 (%s) 不一致，请重新选择", ErrAppContextTargetInvalidated, respObj, expectedObj)
			}
			// Fail closed if the provider omits Object even when no local focus object was pinned.
			if respObj == "" {
				c.observer.ReleaseRequest(pinned.RequestID)
				c.mu.Lock()
				c.metrics.InvalidatedRejections++
				c.mu.Unlock()
				if err := c.checkObjectAllowlists(liveBinding, respObj); err != nil {
					c.recordAudit(pinned.RequestID, pinned.ViewID, respObj, "freeze_summary", false, ErrViewObjectForbidden.Error())
					return nil, err
				}
				c.recordAudit(pinned.RequestID, pinned.ViewID, respObj, "freeze_summary", false, "empty_object")
				return nil, fmt.Errorf("%w: 视图上下文未返回有效对象标识，请重新选择", ErrAppContextTargetInvalidated)
			}
			if err := c.checkObjectAllowlists(liveBinding, respObj); err != nil {
				c.observer.ReleaseRequest(pinned.RequestID)
				c.mu.Lock()
				c.metrics.InvalidatedRejections++
				c.mu.Unlock()
				c.recordAudit(pinned.RequestID, pinned.ViewID, respObj, "freeze_summary", false, ErrViewObjectForbidden.Error())
				return nil, err
			}
			target.ObjectID = respObj
			savedRev, draftRev, tc := parseStructuredRevisionAndTimecode(qRes.Revision, qRes.Selection)
			if draftRev != "" {
				target.DraftRevision = draftRev
			}
			if savedRev != "" {
				target.SavedRevision = savedRev
			}
			target.Dirty = qRes.Dirty
			if sel := strings.TrimSpace(qRes.Selection); sel != "" {
				target.SelectionAnchor = sel
			}
			if tc != nil {
				tc.Source = "app_context"
				target.Timecode = tc
			}
			target.ProviderUsed = true
		} else {
			// Provider unavailable/unsupported -> graceful degradation to universal observation (app-context.md §6).
			target.UniversalFallback = true
			target.LimitationNote = "当前页面未提供可用的业务上下文，已回退到通用只读观察（仅建议，不直接覆盖未保存草稿）。"
		}
	} else {
		target.UniversalFallback = true
		target.LimitationNote = "当前页面未接入可选 App Context，已自动使用通用只读观察。"
	}

	// For timeline requests, prefer an explicitly authorized timecode tool when App Context did not supply one (V2-32).
	if req.Need == AppContextNeedTimelineTimecode && (target.Timecode == nil || !target.Timecode.ExactTimecodeVerified) {
		if timecodeTool != nil {
			c.mu.Lock()
			c.metrics.TimecodeToolQueries++
			c.mu.Unlock()
			tc, tErr := invokeTimecodeTool(qCtx, timecodeTool, TimecodeQueryRequest{
				ViewID:   target.ViewID,
				AppID:    target.AppID,
				Origin:   target.Origin,
				ObjectID: target.ObjectID,
			})
			if errors.Is(tErr, context.DeadlineExceeded) {
				c.mu.Lock()
				c.metrics.TimeoutFailures++
				c.mu.Unlock()
			} else if tErr == nil && tc.ExactTimecodeVerified {
				tc.Source = "tool"
				target.Timecode = &tc
			}
		}
		if target.Timecode == nil || !target.Timecode.ExactTimecodeVerified {
			target.LimitationNote = "缺少已授权的时间码查询工具或业务上下文；仅可基于画面定位，不能凭静态图推断精确时间码、运动节奏或声音。"
		}
	}

	// Re-verify live view binding and fail-closed object allowlists right before
	// storing so close/navigation/crash or ungranted objects in universal fallback /
	// timecode paths are never stored.
	liveBinding, err := c.verifyLiveBindingWithCopy(pinned.ViewID, pinned.NavEpoch, pinned.Origin)
	if err != nil {
		c.observer.ReleaseRequest(pinned.RequestID)
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		c.recordAudit(pinned.RequestID, pinned.ViewID, pinned.ObjectID, "freeze_target", false, err.Error())
		return nil, err
	}
	if err := c.checkObjectAllowlists(liveBinding, target.ObjectID); err != nil {
		c.observer.ReleaseRequest(pinned.RequestID)
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		c.recordAudit(pinned.RequestID, pinned.ViewID, target.ObjectID, "freeze_target", false, ErrViewObjectForbidden.Error())
		return nil, err
	}

	c.storeFrozen(target)
	c.recordAudit(target.RequestID, target.ViewID, target.ObjectID, "freeze_target", true, "frozen")
	return target.Clone(), nil
}

func invokeTimecodeTool(ctx context.Context, fn TimecodeToolFunc, req TimecodeQueryRequest) (TimelineTimecodeInfo, error) {
	type tcResult struct {
		tc  TimelineTimecodeInfo
		err error
	}
	ch := make(chan tcResult, 1)
	go func() {
		tc, err := fn(ctx, req)
		ch <- tcResult{tc: tc, err: err}
	}()
	select {
	case <-ctx.Done():
		return TimelineTimecodeInfo{}, ctx.Err()
	case out := <-ch:
		return out.tc, out.err
	}
}

func (c *AppContextCoordinator) storeFrozen(t *FrozenAppTarget) {
	c.mu.Lock()
	c.frozen[t.RequestID] = t
	c.metrics.FreezeSucceeded++
	c.mu.Unlock()
}

// FrozenTarget returns a safe copy of the request's frozen target if still active.
func (c *AppContextCoordinator) FrozenTarget(requestID string) (*FrozenAppTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.frozen[requestID]
	if !ok || f == nil {
		return nil, false
	}
	return f.Clone(), true
}

// ReleaseRequest releases all transient App Context and P2-18 observation
// handles bound to requestID once the turn finishes (app-context.md §4.5, V2-23).
func (c *AppContextCoordinator) ReleaseRequest(requestID string) {
	c.mu.Lock()
	if f, ok := c.frozen[requestID]; ok && !f.Released {
		f.Released = true
		delete(c.frozen, requestID)
		c.metrics.ReleasedCount++
	}
	c.mu.Unlock()
	if c.observer != nil {
		c.observer.ReleaseRequest(requestID)
	}
	c.recordAudit(requestID, "", "", "release_request", true, "released")
}

// ReadFrozenSegment retrieves ONLY the referenced excerpt or object metadata for
// a previously frozen request, enforcing caller scope, target integrity,
// credential redaction, byte bounds, and D41 random-nonce untrusted fencing
// (app-context.md §3-4, V2-17, V2-18, V2-23, V2-26).
func (c *AppContextCoordinator) ReadFrozenSegment(ctx context.Context, requestID string, opts ReadSegmentOptions) (*FencedAppContextExcerpt, error) {
	if opts.Caller != "" && opts.Caller != ContextCallerMainTurn {
		c.recordAudit(requestID, "", "", "read_segment", false, ErrAppContextCallerForbidden.Error())
		return nil, ErrAppContextCallerForbidden
	}

	c.mu.Lock()
	f, exists := c.frozen[requestID]
	maxBytes := c.maxBytes
	if opts.MaxBytes > 0 && opts.MaxBytes < maxBytes {
		maxBytes = opts.MaxBytes
	}
	timeout := c.timeout
	if opts.Timeout > 0 {
		timeout = opts.Timeout
	}
	c.mu.Unlock()

	if !exists || f == nil {
		return nil, ErrAppContextNotFound
	}
	frozen := f.Clone()
	if frozen.Released {
		return nil, ErrAppContextReleased
	}
	if frozen.ViewInvalidated {
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: 原视图已发生 %s，请重新定位", ErrAppContextTargetInvalidated, frozen.InvalidatedReason)
	}
	if err := c.verifyLiveBinding(frozen.ViewID, frozen.NavEpoch, frozen.Origin); err != nil {
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		return nil, err
	}

	// Reference-only mode: return redacted object/anchor metadata without reading any body (V2-23).
	if !opts.NeedExcerpt || frozen.Need == AppContextNeedReferenceOnly {
		c.mu.Lock()
		c.metrics.ReferenceOnlyStops++
		c.mu.Unlock()
		rawSummary := fmt.Sprintf("object=%s anchor=%s revision=%s dirty=%t", frozen.ObjectID, frozen.SelectionAnchor, frozen.DraftRevision, frozen.Dirty)
		cleanSummary, redacted, truncated := sanitizeAndBoundExcerpt(rawSummary, maxBytes)
		sourceTag, tagRedacted := sanitizeSourceTag(fmt.Sprintf("app-ref:%s/%s", frozen.AppID, frozen.ObjectID))
		res := &FencedAppContextExcerpt{
			RequestID:       frozen.RequestID,
			ViewID:          frozen.ViewID,
			AppID:           frozen.AppID,
			NavEpoch:        frozen.NavEpoch,
			Origin:          frozen.Origin,
			Trust:           frozen.Trust,
			ObjectID:        frozen.ObjectID,
			DraftRevision:   frozen.DraftRevision,
			SavedRevision:   frozen.SavedRevision,
			Dirty:           frozen.Dirty,
			SelectionAnchor: frozen.SelectionAnchor,
			ModeUsed:        "reference_only",
			Truncated:       truncated,
			RedactedSecrets: redacted || tagRedacted,
			RawExcerpt:      cleanSummary,
			FencedForModel:  persona.WrapExternalContent(sourceTag, cleanSummary),
			LimitationNote:  frozen.LimitationNote,
		}
		c.recordAudit(frozen.RequestID, frozen.ViewID, frozen.ObjectID, "read_reference", true, "reference_only")
		return res, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Prefer universal observation when optional App Context was not needed or requested.
	useProvider := frozen.ProviderUsed && !opts.AllowUniversalOnly && c.tsBridge != nil && c.tsBridge.HasActiveContextProvider(frozen.ViewID)
	if useProvider {
		c.mu.Lock()
		c.metrics.ContextSelectionQueries++
		c.mu.Unlock()

		qRes, status, err := c.tsBridge.QueryViewContext(qCtx, frozen.ViewID, ContextQueryRequest{
			Kind:      ContextQuerySelection,
			Object:    frozen.ObjectID,
			Revision:  frozen.DraftRevision,
			Selection: frozen.SelectionAnchor,
		})
		if status == BridgeStatusTimeout || errors.Is(err, context.DeadlineExceeded) {
			c.mu.Lock()
			c.metrics.TimeoutFailures++
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: 读取选中片段超时，请重新选择", ErrAppContextTimeout)
		}
		if status == BridgeStatusStaleTarget || status == BridgeStatusDenied || errors.Is(err, ErrViewChannelRevoked) {
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: 目标片段或版本已失效，请重新选择", ErrAppContextStale)
		}
		if err != nil || status != BridgeStatusOK {
			return nil, fmt.Errorf("%w: %v", ErrAppContextUnavailable, err)
		}
		if err := c.verifyLiveBinding(frozen.ViewID, frozen.NavEpoch, frozen.Origin); err != nil {
			return nil, err
		}
		// Fail closed on missing or mismatched object/revision when reading a frozen segment (V2-17, V2-18).
		respObj := strings.TrimSpace(qRes.Object)
		if frozen.ObjectID != "" && respObj != frozen.ObjectID {
			return nil, fmt.Errorf("%w: expected object %q got %q", ErrAppContextStale, frozen.ObjectID, respObj)
		}
		_, respDraftRev, _ := parseStructuredRevisionAndTimecode(qRes.Revision, qRes.Selection)
		if frozen.DraftRevision != "" && respDraftRev != frozen.DraftRevision {
			return nil, fmt.Errorf("%w: expected revision %q got %q", ErrAppContextStale, frozen.DraftRevision, respDraftRev)
		}

		clean, redacted, truncated := sanitizeAndBoundExcerpt(qRes.Text, maxBytes)
		sourceTag, tagRedacted := sanitizeSourceTag(fmt.Sprintf("app-context:%s/%s@rev=%s", frozen.AppID, frozen.ObjectID, frozen.DraftRevision))
		c.recordAudit(frozen.RequestID, frozen.ViewID, frozen.ObjectID, "read_segment", true, "app_context")
		return &FencedAppContextExcerpt{
			RequestID:       frozen.RequestID,
			ViewID:          frozen.ViewID,
			AppID:           frozen.AppID,
			NavEpoch:        frozen.NavEpoch,
			Origin:          frozen.Origin,
			Trust:           frozen.Trust,
			ObjectID:        frozen.ObjectID,
			DraftRevision:   frozen.DraftRevision,
			SavedRevision:   frozen.SavedRevision,
			Dirty:           qRes.Dirty || frozen.Dirty,
			SelectionAnchor: frozen.SelectionAnchor,
			ModeUsed:        "app_context",
			Truncated:       truncated,
			RedactedSecrets: redacted || tagRedacted,
			RawExcerpt:      clean,
			FencedForModel:  persona.WrapExternalContent(sourceTag, clean),
		}, nil
	}

	// Universal WebView observation fallback/default path (V2-23, app-context.md §1, §6).
	if c.observer == nil {
		return nil, ErrAppContextUnavailable
	}
	c.mu.Lock()
	c.metrics.UniversalFocusReads++
	c.mu.Unlock()

	focusRes, err := c.observer.ObserveFocus(qCtx, FocusObserveRequest{
		RequestID:         frozen.RequestID,
		Pinned:            frozen.PinnedTarget,
		AppID:             frozen.AppID,
		ExpectedViewID:    frozen.ViewID,
		ExpectedNavEpoch:  frozen.NavEpoch,
		ExpectedOrigin:    frozen.Origin,
		IncludeContext:    true,
		MaxSelectionRunes: maxBytes / 2,
	})
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, context.DeadlineExceeded) {
			c.mu.Lock()
			c.metrics.TimeoutFailures++
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: %v", ErrAppContextTimeout, err)
		}
		if errors.Is(err, ErrObserveRefExpired) {
			c.mu.Lock()
			c.metrics.InvalidatedRejections++
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: %v", ErrAppContextTargetInvalidated, err)
		}
		return nil, err
	}

	rawText := strings.TrimSpace(focusRes.SelectedText)
	if rawText == "" {
		rawText = strings.TrimSpace(focusRes.BeforeContext + " " + focusRes.AfterContext)
	}
	clean, redacted, truncated := sanitizeAndBoundExcerpt(rawText, maxBytes)
	sourceTag, tagRedacted := sanitizeSourceTag(fmt.Sprintf("webview-observe:%s/%s", frozen.AppID, frozen.Origin))
	c.recordAudit(frozen.RequestID, frozen.ViewID, frozen.ObjectID, "read_segment", true, "universal_observe")
	return &FencedAppContextExcerpt{
		RequestID:       frozen.RequestID,
		ViewID:          frozen.ViewID,
		AppID:           frozen.AppID,
		NavEpoch:        frozen.NavEpoch,
		Origin:          frozen.Origin,
		Trust:           frozen.Trust,
		ObjectID:        frozen.ObjectID,
		DraftRevision:   frozen.DraftRevision,
		SavedRevision:   frozen.SavedRevision,
		Dirty:           frozen.Dirty,
		SelectionAnchor: frozen.SelectionAnchor,
		ModeUsed:        "universal_observe",
		Truncated:       truncated || focusRes.Truncated,
		RedactedSecrets: redacted || tagRedacted,
		RawExcerpt:      clean,
		FencedForModel:  persona.WrapExternalContent(sourceTag, clean),
		LimitationNote:  frozen.LimitationNote,
	}, nil
}

// ObserveTimeline inspects a self-drawn Canvas timeline view on demand (V2-32).
// It allows targeted local screenshots for visual layout positioning (only when
// agent supports vision) and strictly separates verified timecodes from static
// image guesses: without an authorized timecode tool or App Context, it NEVER
// claims exact timecodes, motion, or audio!
func (c *AppContextCoordinator) ObserveTimeline(ctx context.Context, requestID string, req TimelineObserveRequest) (*TimelineObserveResult, error) {
	if req.Caller != "" && req.Caller != ContextCallerMainTurn {
		return nil, ErrAppContextCallerForbidden
	}

	c.mu.Lock()
	f, exists := c.frozen[requestID]
	timeout := c.timeout
	if req.Timeout > 0 {
		timeout = req.Timeout
	}
	timecodeTool := c.timecodeTool
	c.mu.Unlock()

	if !exists || f == nil {
		return nil, ErrAppContextNotFound
	}
	frozen := f.Clone()
	if frozen.Released {
		return nil, ErrAppContextReleased
	}
	if frozen.ViewInvalidated {
		return nil, fmt.Errorf("%w: %s", ErrAppContextTargetInvalidated, frozen.InvalidatedReason)
	}
	if err := c.verifyLiveBinding(frozen.ViewID, frozen.NavEpoch, frozen.Origin); err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out := &TimelineObserveResult{
		RequestID: frozen.RequestID,
		ViewID:    frozen.ViewID,
		NavEpoch:  frozen.NavEpoch,
		ObjectID:  frozen.ObjectID,
	}

	// Step 1: Optional targeted local screenshot strictly for visual positioning (only if agent supports vision).
	if req.IncludeVisualPosition && req.Agent.SupportsVision && c.observer != nil {
		shotRes, err := c.observer.ObserveScreenshot(qCtx, ScreenshotObserveRequest{
			RequestID:           frozen.RequestID,
			Pinned:              frozen.PinnedTarget,
			AppID:               frozen.AppID,
			ExpectedViewID:      frozen.ViewID,
			ExpectedNavEpoch:    frozen.NavEpoch,
			ExpectedOrigin:      frozen.Origin,
			Agent:               req.Agent,
			Scope:               ScreenshotScopeElement,
			TargetNodeID:        req.TargetNodeID,
			ExplicitLogicalRect: req.ExplicitLogicalRect,
		})
		if err == nil && shotRes != nil {
			refCopy := shotRes.Ref
			out.Screenshot = &refCopy
			c.mu.Lock()
			c.metrics.ScreenshotsTaken++
			c.mu.Unlock()
		}
	}

	// Step 2: Check already-frozen verified timecode or query authorized timecode tool.
	if frozen.Timecode != nil && frozen.Timecode.ExactTimecodeVerified {
		tc := *frozen.Timecode
		out.Timecode = &tc
		out.ExactTimecodeVerified = true
		out.MotionAudioVerified = tc.MotionAudioVerified
	} else if timecodeTool != nil {
		c.mu.Lock()
		c.metrics.TimecodeToolQueries++
		c.mu.Unlock()
		tc, err := invokeTimecodeTool(qCtx, timecodeTool, TimecodeQueryRequest{
			ViewID:   frozen.ViewID,
			AppID:    frozen.AppID,
			Origin:   frozen.Origin,
			ObjectID: frozen.ObjectID,
		})
		if errors.Is(err, context.DeadlineExceeded) {
			c.mu.Lock()
			c.metrics.TimeoutFailures++
			c.mu.Unlock()
		} else if err == nil && tc.ExactTimecodeVerified {
			tc.Source = "tool"
			out.Timecode = &tc
			out.ExactTimecodeVerified = true
			out.MotionAudioVerified = tc.MotionAudioVerified
		}
	}

	// Re-verify live view binding after screenshot / timecodeTool I/O.
	if err := c.verifyLiveBinding(frozen.ViewID, frozen.NavEpoch, frozen.Origin); err != nil {
		c.mu.Lock()
		c.metrics.InvalidatedRejections++
		c.mu.Unlock()
		return nil, err
	}

	if !out.ExactTimecodeVerified {
		out.VisualPositionOnly = true
		out.MotionAudioVerified = false
		out.LimitationNote = "仅可见静态画面用于位置定位；缺少已授权的时间码查询工具或可选增强，不能凭静态截图判断精确时间码、运动节奏或声音。"
	} else if !out.MotionAudioVerified {
		out.LimitationNote = "已核实精确时间码，但未取得对应视频/音频片段；不凭静态画面推断运动或声音效果。"
	}

	c.recordAudit(frozen.RequestID, frozen.ViewID, frozen.ObjectID, "observe_timeline", true, fmt.Sprintf("verified_tc=%t", out.ExactTimecodeVerified))
	return out, nil
}

// Metrics returns a copy of the coordinator's telemetry counters.
func (c *AppContextCoordinator) Metrics() AppContextMetrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metrics
}

// AuditLog returns a copy of non-secret audit entries.
func (c *AppContextCoordinator) AuditLog() []AppContextAuditEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]AppContextAuditEntry, len(c.audit))
	copy(out, c.audit)
	return out
}

func (c *AppContextCoordinator) verifyLiveBinding(viewID string, expectedEpoch uint64, expectedOrigin string) error {
	_, err := c.verifyLiveBindingWithCopy(viewID, expectedEpoch, expectedOrigin)
	return err
}

func (c *AppContextCoordinator) verifyLiveBindingWithCopy(viewID string, expectedEpoch uint64, expectedOrigin string) (ViewBinding, error) {
	if c.sidebar == nil {
		return ViewBinding{}, ErrAppContextUnavailable
	}
	b, ok := c.sidebar.BindingForViewID(viewID)
	if !ok || b.Revoked {
		return ViewBinding{}, fmt.Errorf("%w: view %s closed or revoked", ErrAppContextTargetInvalidated, viewID)
	}
	if b.NavEpoch != expectedEpoch || b.Origin != expectedOrigin {
		return ViewBinding{}, fmt.Errorf("%w: view %s navigated (epoch %d->%d, origin %s->%s)", ErrAppContextTargetInvalidated, viewID, expectedEpoch, b.NavEpoch, expectedOrigin, b.Origin)
	}
	return b, nil
}

// checkObjectAllowlists enforces both SideAppDescriptor.GrantedObjects and
// TSBridgeGrant.AllowedObjects fail-closed (an empty objID never passes when
// either allowlist is non-empty).
func (c *AppContextCoordinator) checkObjectAllowlists(liveBinding ViewBinding, objID string) error {
	obj := strings.TrimSpace(objID)
	if len(liveBinding.GrantedObjects) > 0 && (obj == "" || !liveBinding.GrantedObjects[obj]) {
		return fmt.Errorf("%w: object %q not granted to view %s", ErrViewObjectForbidden, obj, liveBinding.ViewID)
	}
	if c.tsBridge != nil {
		if allowed := c.tsBridge.AllowedObjectsForView(liveBinding.ViewID); len(allowed) > 0 && (obj == "" || !allowed[obj]) {
			return fmt.Errorf("%w: object %q not in bridge AllowedObjects for view %s", ErrViewObjectForbidden, obj, liveBinding.ViewID)
		}
	}
	return nil
}

func (c *AppContextCoordinator) recordAudit(requestID, viewID, objectID, action string, allowed bool, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := AppContextAuditEntry{
		Timestamp: c.nowFn(),
		RequestID: requestID,
		ViewID:    viewID,
		ObjectID:  objectID,
		Action:    action,
		Allowed:   allowed,
		Reason:    reason,
	}
	if len(c.audit) >= maxAppContextAuditEntries {
		c.audit = append(c.audit[1:], entry)
	} else {
		c.audit = append(c.audit, entry)
	}
}

// sanitizeAndBoundExcerpt redacts credential patterns and truncates to maxBytes
// on a valid UTF-8 boundary so model inputs never contain secrets or blow context
// budgets (V2-18).
func sanitizeAndBoundExcerpt(raw string, maxBytes int) (clean string, redacted bool, truncated bool) {
	s, scrubbed := ScrubSensitiveTokens(raw)
	redacted = scrubbed
	for _, re := range []*regexp.Regexp{secretBearerRe, secretOwnerEnvRe, secretKeyAssignRe, secretPrefixRe} {
		next := re.ReplaceAllString(s, "[REDACTED_SECRET]")
		if next != s {
			redacted = true
			s = next
		}
	}
	if maxBytes > 0 && len(s) > maxBytes {
		truncated = true
		cut := maxBytes
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		s = s[:cut]
	}
	return s, redacted, truncated
}

// sanitizeSourceTag scrubs credentials and strips attribute-breaking characters
// from untrusted metadata before interpolating into WrapExternalContent's source attribute.
func sanitizeSourceTag(raw string) (string, bool) {
	clean, redacted, _ := sanitizeAndBoundExcerpt(raw, maxSourceTagBytes)
	clean = strings.NewReplacer("\r", " ", "\n", " ", `"`, "'", "\x00", "").Replace(clean)
	return clean, redacted
}

// parseStructuredRevisionAndTimecode parses optional metadata from a
// `context.provide` response's Revision / Selection fields without requiring
// changes to P2-17's wire schema:
//   - Revision may be plain ("15"), "saved:12|draft:15", or JSON `{"saved":"12","draft":"15"}`
//   - Selection may optionally carry JSON timecode metadata `{"playhead_ms":12500,"clip_id":"clip-7","fps":"30"}`
func parseStructuredRevisionAndTimecode(revField, selField string) (savedRev, draftRev string, tc *TimelineTimecodeInfo) {
	rev := strings.TrimSpace(revField)
	if rev != "" {
		if strings.HasPrefix(rev, "{") {
			var parsed struct {
				Saved string `json:"saved"`
				Draft string `json:"draft"`
			}
			if json.Unmarshal([]byte(rev), &parsed) == nil {
				savedRev = strings.TrimSpace(parsed.Saved)
				draftRev = strings.TrimSpace(parsed.Draft)
			}
		} else if strings.Contains(rev, "|") {
			for _, part := range strings.Split(rev, "|") {
				k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
				if !ok {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "saved":
					savedRev = strings.TrimSpace(v)
				case "draft":
					draftRev = strings.TrimSpace(v)
				}
			}
		} else {
			draftRev = rev
		}
	}

	sel := strings.TrimSpace(selField)
	if strings.HasPrefix(sel, "{") {
		var parsed struct {
			PlayheadMS          *int64 `json:"playhead_ms"`
			RangeStartMS        int64  `json:"range_start_ms"`
			RangeEndMS          int64  `json:"range_end_ms"`
			ClipID              string `json:"clip_id"`
			FPS                 string `json:"fps"`
			MotionAudioVerified bool   `json:"motion_audio_verified"`
		}
		if json.Unmarshal([]byte(sel), &parsed) == nil && parsed.PlayheadMS != nil {
			tc = &TimelineTimecodeInfo{
				PlayheadMS:            *parsed.PlayheadMS,
				RangeStartMS:          parsed.RangeStartMS,
				RangeEndMS:            parsed.RangeEndMS,
				ClipID:                strings.TrimSpace(parsed.ClipID),
				FPS:                   strings.TrimSpace(parsed.FPS),
				ExactTimecodeVerified: true,
				MotionAudioVerified:   parsed.MotionAudioVerified,
			}
		}
	} else if strings.HasPrefix(sel, "tc:") {
		// Compact format: "tc:<ms>@<clip>"
		rest := strings.TrimPrefix(sel, "tc:")
		msPart, clipPart, _ := strings.Cut(rest, "@")
		if ms, err := strconv.ParseInt(strings.TrimSpace(msPart), 10, 64); err == nil && ms >= 0 {
			tc = &TimelineTimecodeInfo{
				PlayheadMS:            ms,
				ClipID:                strings.TrimSpace(clipPart),
				ExactTimecodeVerified: true,
				MotionAudioVerified:   false,
			}
		}
	}

	return savedRev, draftRev, tc
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
