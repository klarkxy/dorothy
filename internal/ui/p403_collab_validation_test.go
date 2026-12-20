package ui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// CollabTelemetry records deterministic observation, capture, model-turn, and
// write-back counters across both writing and video timeline surfaces (Issue #34 step 3, V4-03).
type CollabTelemetry struct {
	// Content read volume (bytes read from page into D41-fenced model inputs).
	UniversalContentReadBytes  int64 `json:"universal_content_read_bytes"`
	AppContextContentReadBytes int64 `json:"app_context_content_read_bytes"`
	TotalContentReadBytes      int64 `json:"total_content_read_bytes"`

	// Observation & optional App Context call counts.
	UniversalFocusReads        int `json:"universal_focus_reads"`
	UniversalSnapshotReads     int `json:"universal_snapshot_reads"`
	AppContextSummaryQueries   int `json:"app_context_summary_queries"`
	AppContextSelectionQueries int `json:"app_context_selection_queries"`
	TimecodeToolQueries        int `json:"timecode_tool_queries"`

	// Screenshot counts & bytes (must be 0 during idle, editing, chitchat, and selection-sufficient turns).
	ScreenshotCount        int   `json:"screenshot_count"`
	ScreenshotBytes        int64 `json:"screenshot_bytes"`
	RawWebViewCaptureCalls int   `json:"raw_webview_capture_calls"`

	// Model turns triggered strictly by explicit master chat turns.
	ModelTurns int `json:"model_turns"`

	// Zero-polling / zero-background-capture invariants.
	LocalEditEventsReported int `json:"local_edit_events_reported"`
	BackgroundPolls         int `json:"background_polls"`
	BackgroundSkipped       int `json:"background_skipped"`
	UnrelatedSkipped        int `json:"unrelated_skipped"`

	// Collaborative write outcomes.
	WriteAppliedToDraft int `json:"write_applied_to_draft"`
	WriteSaved          int `json:"write_saved"`
	WriteConflicts      int `json:"write_conflicts"`
	WriteTargetInvalid  int `json:"write_target_invalid"`
	SuggestionsOnly     int `json:"suggestions_only"`
	DraftsPreserved     int `json:"drafts_preserved"`
}

// WritingCollabTurnRequest describes one master collaboration turn targeting a writing page.
type WritingCollabTurnRequest struct {
	RequestID             string
	MessageText           string
	ExplicitQuote         *ViewSelectionRef
	NeedOverride          AppContextRequirement // optional; defaults to UniversalSelection for read-only or BusinessRevision for write-back
	RequestWriteBack      bool
	PersistSave           bool
	Target                CollabPatchTarget
	AssertObjectID        string
	KeepFrozenAfterTurn   bool
	AfterFreezeBeforeRead func()
	AfterReadBeforeApply  func()
	ProposeFn             func(originalText string) string
}

// WritingCollabTurnResult captures the full observable result and telemetry delta
// of one writing collaboration turn.
type WritingCollabTurnResult struct {
	RequestID        string
	Frozen           *FrozenAppTarget
	Excerpt          *FencedAppContextExcerpt
	OriginalText     string
	ProposedText     string
	OriginalDiff     string
	ApplyResult      *CollabApplyResult
	ContentReadBytes int
	ReadMode         string // "reference_only" | "universal_observe" | "app_context"
	ScreenshotsDelta int
	AppContextDelta  int
	ModelTurnsDelta  int
}

// TimelineCollabTurnRequest describes one master collaboration turn targeting a video timeline sample.
type TimelineCollabTurnRequest struct {
	RequestID                string
	MessageText              string
	ExplicitQuote            *ViewSelectionRef
	Agent                    AgentCapabilities
	IncludeVisualPosition    bool
	ReadNeighborClips        bool
	RequestWriteBack         bool
	ProposedNote             string
	Target                   CollabPatchTarget
	KeepFrozenAfterTurn      bool
	AfterFreezeBeforeObserve func()
}

// TimelineCollabTurnResult captures clip/timecode locating, visual-only degradation,
// write-back guard outcome, and telemetry delta for one timeline turn.
type TimelineCollabTurnResult struct {
	RequestID             string
	Frozen                *FrozenAppTarget
	ObserveResult         *TimelineObserveResult
	NeighborSummary       *TimelineNeighborSummary
	Excerpt               *FencedAppContextExcerpt
	ApplyResult           *CollabApplyResult
	ExactTimecodeVerified bool
	MotionAudioVerified   bool
	GuessedTimecode       bool // invariant: always false when ExactTimecodeVerified == false (V4-03)
	VisualPositionOnly    bool
	ScreenshotTaken       bool
	LimitationNote        string
	ContentReadBytes      int
	ScreenshotsDelta      int
	ModelTurnsDelta       int
}

// CollabValidationSession orchestrates unified collaboration turns across both
// WritingSamplePage and TimelineSamplePage on top of Dorothy's single shared
// runtime stack (SidebarManager + WebViewObserver + TSBridgeHost +
// AppContextCoordinator + CollabEditCoordinator).
type CollabValidationSession struct {
	mu sync.Mutex

	sidebar  *SidebarManager
	observer *WebViewObserver
	tsBridge *TSBridgeHost
	ctxCoord *AppContextCoordinator
	collab   *CollabEditCoordinator

	writing  *WritingSamplePage
	timeline *TimelineSamplePage

	universalReadBytes  int64
	appContextReadBytes int64
	modelTurns          int
}

// CollabValidationSessionOptions wires an existing or newly constructed sidebar stack.
type CollabValidationSessionOptions struct {
	Sidebar      *SidebarManager
	TSBridge     *TSBridgeHost
	TimecodeTool TimecodeToolFunc
	Timeout      time.Duration
	Now          func() time.Time
}

// NewCollabValidationSession constructs a unified P4-03 collaboration session.
func NewCollabValidationSession(opts CollabValidationSessionOptions) (*CollabValidationSession, error) {
	if opts.Sidebar == nil {
		return nil, errors.New("collab validation: sidebar manager is required")
	}
	tsBridge := opts.TSBridge
	if tsBridge == nil {
		tsBridge = NewTSBridgeHost(TSBridgeHostOptions{
			Sidebar: opts.Sidebar,
			Now:     opts.Now,
		})
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	ctxCoord := NewAppContextCoordinator(AppContextCoordinatorOptions{
		Sidebar:      opts.Sidebar,
		Observer:     opts.Sidebar.Observer(),
		TSBridge:     tsBridge,
		TimecodeTool: opts.TimecodeTool,
		Timeout:      timeout,
		Now:          opts.Now,
	})
	collabCoord := NewCollabEditCoordinator(ctxCoord)

	return &CollabValidationSession{
		sidebar:  opts.Sidebar,
		observer: opts.Sidebar.Observer(),
		tsBridge: tsBridge,
		ctxCoord: ctxCoord,
		collab:   collabCoord,
	}, nil
}

func (s *CollabValidationSession) Sidebar() *SidebarManager           { return s.sidebar }
func (s *CollabValidationSession) Observer() *WebViewObserver         { return s.observer }
func (s *CollabValidationSession) TSBridge() *TSBridgeHost            { return s.tsBridge }
func (s *CollabValidationSession) AppContext() *AppContextCoordinator { return s.ctxCoord }
func (s *CollabValidationSession) CollabEdit() *CollabEditCoordinator { return s.collab }

// AttachWriting binds a mounted WritingSamplePage for telemetry and capability reporting.
func (s *CollabValidationSession) AttachWriting(w *WritingSamplePage) {
	s.mu.Lock()
	s.writing = w
	s.mu.Unlock()
}

// AttachTimeline binds a mounted TimelineSamplePage (and wires its timecode tool if enabled).
func (s *CollabValidationSession) AttachTimeline(tl *TimelineSamplePage, wireTimecodeTool bool) {
	s.mu.Lock()
	s.timeline = tl
	s.mu.Unlock()
	if wireTimecodeTool && tl != nil {
		s.ctxCoord.SetTimecodeTool(tl.TimecodeTool())
	} else {
		s.ctxCoord.SetTimecodeTool(nil)
	}
}

// HandleChitchat processes an ordinary unrelated master message.
// Guarantees ZERO page captures, ZERO WebView probes, ZERO App Context queries,
// and ZERO content bytes read (V4-03).
func (s *CollabValidationSession) HandleChitchat(ctx context.Context, requestID, message string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	frozen, err := s.ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        requestID,
		MessageText:      message,
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedNone,
		BindToActiveView: false,
		AutoDetectDeixis: true,
	})
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	s.modelTurns++
	s.mu.Unlock()
	return frozen != nil, nil
}

// HandleBackgroundEvent processes a background task completion, reminder, or idle
// wakeup without touching any active page or triggering a model turn (V4-03).
func (s *CollabValidationSession) HandleBackgroundEvent(ctx context.Context, requestID string, source MessageTriggerSource) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if source == "" || source == TriggerMasterMessage {
		source = TriggerBackgroundEvent
	}
	frozen, err := s.ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        requestID,
		MessageText:      "后台提醒：任务已完成",
		Source:           source,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedUniversalSelection,
		BindToActiveView: true,
		AutoDetectDeixis: true,
	})
	if err != nil {
		return false, err
	}
	return frozen != nil, nil
}

// RunWritingCollabTurn executes one complete writing collaboration turn using
// generic WebView observation first, falling back to optional App Context only
// when revision-checked write-back is requested (V4-03, app-context.md §1, §5).
func (s *CollabValidationSession) RunWritingCollabTurn(ctx context.Context, req WritingCollabTurnRequest) (*WritingCollabTurnResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	beforeObs := s.observer.Metrics()
	beforeCtx := s.ctxCoord.Metrics()

	need := req.NeedOverride
	if need == "" {
		if req.RequestWriteBack {
			need = AppContextNeedBusinessRevision
		} else {
			need = AppContextNeedUniversalSelection
		}
	}

	frozen, err := s.ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        req.RequestID,
		MessageText:      req.MessageText,
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             need,
		ExplicitQuote:    req.ExplicitQuote,
		BindToActiveView: req.ExplicitQuote == nil,
		AutoDetectDeixis: true,
	})
	if err != nil {
		return nil, err
	}
	if frozen == nil {
		return nil, ErrAppContextNotFound
	}
	if !req.KeepFrozenAfterTurn {
		defer s.ctxCoord.ReleaseRequest(frozen.RequestID)
	}

	if req.AfterFreezeBeforeRead != nil {
		req.AfterFreezeBeforeRead()
	}

	excerpt, err := s.ctxCoord.ReadFrozenSegment(ctx, frozen.RequestID, ReadSegmentOptions{
		Caller:      ContextCallerMainTurn,
		NeedExcerpt: need != AppContextNeedReferenceOnly,
	})
	if err != nil {
		return nil, err
	}

	readBytes := len(excerpt.RawExcerpt)
	s.mu.Lock()
	if excerpt.ModeUsed == "app_context" {
		s.appContextReadBytes += int64(readBytes)
	} else {
		s.universalReadBytes += int64(readBytes)
	}
	s.modelTurns++
	s.mu.Unlock()

	proposed := excerpt.RawExcerpt
	if req.ProposeFn != nil {
		proposed = req.ProposeFn(excerpt.RawExcerpt)
	} else {
		proposed = strings.TrimSpace(excerpt.RawExcerpt) + "（已精简建议）"
	}
	origDiff := BuildUnifiedDiff("原文选区", "建议修改", excerpt.RawExcerpt, proposed)

	if req.AfterReadBeforeApply != nil {
		req.AfterReadBeforeApply()
	}

	var target CollabPatchTarget
	if req.RequestWriteBack {
		target = req.Target
	}
	applyRes, err := s.collab.ApplyProposal(ctx, CollabApplyRequest{
		RequestID:       frozen.RequestID,
		Caller:          ContextCallerMainTurn,
		Target:          target,
		ObjectID:        req.AssertObjectID,
		OriginalExcerpt: excerpt.RawExcerpt,
		ProposedText:    proposed,
		PersistSave:     req.PersistSave,
	})
	if err != nil {
		return nil, err
	}

	afterObs := s.observer.Metrics()
	afterCtx := s.ctxCoord.Metrics()
	return &WritingCollabTurnResult{
		RequestID:        frozen.RequestID,
		Frozen:           frozen,
		Excerpt:          excerpt,
		OriginalText:     excerpt.RawExcerpt,
		ProposedText:     proposed,
		OriginalDiff:     origDiff,
		ApplyResult:      applyRes,
		ContentReadBytes: readBytes,
		ReadMode:         excerpt.ModeUsed,
		ScreenshotsDelta: afterObs.ScreenshotCalls - beforeObs.ScreenshotCalls,
		AppContextDelta:  (afterCtx.ContextSummaryQueries + afterCtx.ContextSelectionQueries) - (beforeCtx.ContextSummaryQueries + beforeCtx.ContextSelectionQueries),
		ModelTurnsDelta:  1,
	}, nil
}

// RunTimelineCollabTurn executes one video timeline collaboration turn using the
// exact same AppContextCoordinator & CollabEditCoordinator stack (V4-03).
func (s *CollabValidationSession) RunTimelineCollabTurn(ctx context.Context, req TimelineCollabTurnRequest) (*TimelineCollabTurnResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	beforeObs := s.observer.Metrics()

	frozen, err := s.ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        req.RequestID,
		MessageText:      req.MessageText,
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedTimelineTimecode,
		ExplicitQuote:    req.ExplicitQuote,
		BindToActiveView: req.ExplicitQuote == nil,
		AutoDetectDeixis: true,
	})
	if err != nil {
		return nil, err
	}
	if frozen == nil {
		return nil, ErrAppContextNotFound
	}
	if !req.KeepFrozenAfterTurn {
		defer s.ctxCoord.ReleaseRequest(frozen.RequestID)
	}

	if req.AfterFreezeBeforeObserve != nil {
		req.AfterFreezeBeforeObserve()
	}

	obsRes, err := s.ctxCoord.ObserveTimeline(ctx, frozen.RequestID, TimelineObserveRequest{
		Caller:                ContextCallerMainTurn,
		Agent:                 req.Agent,
		IncludeVisualPosition: req.IncludeVisualPosition,
		TargetNodeID:          "timeline-canvas",
	})
	if err != nil {
		return nil, err
	}

	var excerpt *FencedAppContextExcerpt
	var neighbor *TimelineNeighborSummary
	readBytes := 0
	if req.ReadNeighborClips && frozen.ProviderUsed {
		ex, readErr := s.ctxCoord.ReadFrozenSegment(ctx, frozen.RequestID, ReadSegmentOptions{
			Caller:      ContextCallerMainTurn,
			NeedExcerpt: true,
		})
		if readErr != nil {
			return nil, readErr
		}
		excerpt = ex
		readBytes = len(ex.RawExcerpt)
		var parsed TimelineNeighborSummary
		if json.Unmarshal([]byte(ex.RawExcerpt), &parsed) == nil && parsed.SelectedClip.ClipID != "" {
			neighbor = &parsed
		}
	}

	s.mu.Lock()
	if readBytes > 0 {
		if excerpt != nil && excerpt.ModeUsed == "app_context" {
			s.appContextReadBytes += int64(readBytes)
		} else {
			s.universalReadBytes += int64(readBytes)
		}
	}
	s.modelTurns++
	s.mu.Unlock()

	var applyRes *CollabApplyResult
	if req.RequestWriteBack {
		origNote := ""
		if neighbor != nil {
			origNote = neighbor.SelectedClip.TransitionNote
		}
		applyRes, err = s.collab.ApplyProposal(ctx, CollabApplyRequest{
			RequestID:       frozen.RequestID,
			Caller:          ContextCallerMainTurn,
			Target:          req.Target,
			OriginalExcerpt: origNote,
			ProposedText:    req.ProposedNote,
			PersistSave:     false,
		})
		if err != nil {
			return nil, err
		}
	}

	afterObs := s.observer.Metrics()
	// Derived invariant check (V4-03): any non-nil Timecode without ExactTimecodeVerified
	// would represent an unverified / guessed timecode.
	guessedTimecode := obsRes.Timecode != nil && !obsRes.ExactTimecodeVerified
	return &TimelineCollabTurnResult{
		RequestID:             frozen.RequestID,
		Frozen:                frozen,
		ObserveResult:         obsRes,
		NeighborSummary:       neighbor,
		Excerpt:               excerpt,
		ApplyResult:           applyRes,
		ExactTimecodeVerified: obsRes.ExactTimecodeVerified,
		MotionAudioVerified:   obsRes.MotionAudioVerified,
		GuessedTimecode:       guessedTimecode,
		VisualPositionOnly:    obsRes.VisualPositionOnly,
		ScreenshotTaken:       obsRes.Screenshot != nil,
		LimitationNote:        obsRes.LimitationNote,
		ContentReadBytes:      readBytes,
		ScreenshotsDelta:      afterObs.ScreenshotCalls - beforeObs.ScreenshotCalls,
		ModelTurnsDelta:       1,
	}, nil
}

// CapabilityMatrix returns the explicit, separate capability records for writing
// and video timeline surfaces (V4-03, D152).
func (s *CollabValidationSession) CapabilityMatrix() CollabCapabilityMatrix {
	s.mu.Lock()
	w := s.writing
	tl := s.timeline
	s.mu.Unlock()

	var mat CollabCapabilityMatrix
	mat.FullEditorBuilt = false
	if w != nil {
		mat.Writing = w.Capability()
	}
	if tl != nil {
		mat.Timeline = tl.Capability()
	}
	return mat
}

// Telemetry returns a complete snapshot of observation read volume, screenshot
// counts, model turns, zero-polling invariants, and collaborative write outcomes.
func (s *CollabValidationSession) Telemetry() CollabTelemetry {
	obsM := s.observer.Metrics()
	ctxM := s.ctxCoord.Metrics()
	colM := s.collab.Metrics()

	s.mu.Lock()
	uBytes := s.universalReadBytes
	acBytes := s.appContextReadBytes
	turns := s.modelTurns
	w := s.writing
	tl := s.timeline
	s.mu.Unlock()

	rawCaptures := 0
	if w != nil {
		if wv := w.WebView(); wv != nil {
			rawCaptures += wv.CaptureCount()
		}
	}
	if tl != nil {
		if wv := tl.WebView(); wv != nil {
			rawCaptures += wv.CaptureCount()
		}
	}

	return CollabTelemetry{
		UniversalContentReadBytes:  uBytes,
		AppContextContentReadBytes: acBytes,
		TotalContentReadBytes:      uBytes + acBytes,
		UniversalFocusReads:        obsM.FocusCalls,
		UniversalSnapshotReads:     obsM.SnapshotCalls,
		AppContextSummaryQueries:   ctxM.ContextSummaryQueries,
		AppContextSelectionQueries: ctxM.ContextSelectionQueries,
		TimecodeToolQueries:        ctxM.TimecodeToolQueries,
		ScreenshotCount:            obsM.ScreenshotCalls,
		ScreenshotBytes:            obsM.TotalScreenshotBytes,
		RawWebViewCaptureCalls:     rawCaptures,
		ModelTurns:                 turns,
		LocalEditEventsReported:    ctxM.LocalEditEventsReported + obsM.EditEventReports,
		BackgroundPolls:            ctxM.BackgroundPolls,
		BackgroundSkipped:          ctxM.BackgroundSkipped,
		UnrelatedSkipped:           ctxM.UnrelatedSkipped,
		WriteAppliedToDraft:        colM.AppliedToDraftCount,
		WriteSaved:                 colM.SavedCount,
		WriteConflicts:             colM.ConflictCount,
		WriteTargetInvalid:         colM.TargetInvalidCount,
		SuggestionsOnly:            colM.SuggestionOnlyCount,
		DraftsPreserved:            colM.DraftPreservedCount,
	}
}
