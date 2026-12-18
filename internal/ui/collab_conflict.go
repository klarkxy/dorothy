package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Sentinel errors for collaborative editing conflict resolution (P2-19).
var (
	ErrCollabConflictNotFound = errors.New("collaborative conflict record not found")
	ErrCollabConflictResolved = errors.New("collaborative conflict already resolved")
)

// CollabWriteCapability declares what write guarantees an editor or tool offers.
// Tools lacking atomic revision-checked scoped patches MUST never silently
// overwrite unsaved human drafts (app-context.md §5, V2-18).
type CollabWriteCapability string

const (
	WriteCapNone                   CollabWriteCapability = "none"
	WriteCapWholeFileOverwriteOnly CollabWriteCapability = "whole_file_overwrite_only"
	WriteCapScopedRevisionPatch    CollabWriteCapability = "scoped_revision_patch"
)

// CollabWriteStatus explicitly separates read-only suggestions, unsaved draft
// updates, persisted saves, version conflicts, and invalidated targets
// (app-context.md §5, Issue #21).
type CollabWriteStatus string

const (
	CollabStatusSuggestionOnly CollabWriteStatus = "suggestion_only"  // 已生成建议
	CollabStatusAppliedToDraft CollabWriteStatus = "applied_to_draft" // 已应用到草稿（尚未保存）
	CollabStatusSaved          CollabWriteStatus = "saved"            // 已保存（有明确保存回执）
	CollabStatusConflict       CollabWriteStatus = "conflict"         // 冲突，已保留主人现稿
	CollabStatusTargetInvalid  CollabWriteStatus = "target_invalid"   // 目标失效或未授权
)

// CollabConflictReason classifies why a collaborative write was blocked so the
// UI can display honest feedback and actionable recovery options (V2-17, V2-18).
type CollabConflictReason string

const (
	ConflictNone                    CollabConflictReason = ""
	ConflictRevisionMismatch        CollabConflictReason = "revision_mismatch"
	ConflictAnchorInvalidated       CollabConflictReason = "anchor_invalidated"
	ConflictViewReloadedOrClosed    CollabConflictReason = "view_reloaded_or_closed"
	ConflictWholeFileOnly           CollabConflictReason = "whole_file_only"
	ConflictUnsavedDraftInvisible   CollabConflictReason = "unsaved_draft_invisible"
	ConflictUnauthorized            CollabConflictReason = "unauthorized"
	ConflictMissingExpectedRevision CollabConflictReason = "missing_expected_revision"
	ConflictTargetDrift             CollabConflictReason = "target_drift"
)

// CollabResolutionAction enumerates master-controlled conflict resolution steps.
type CollabResolutionAction string

const (
	ResolutionKeepLocalDraft    CollabResolutionAction = "keep_local_draft"
	ResolutionPreviewDiff       CollabResolutionAction = "preview_diff"
	ResolutionRebaseAndReapply  CollabResolutionAction = "rebase_reapply"
	ResolutionApplyAsSuggestion CollabResolutionAction = "apply_as_suggestion"
)

// CollabPatchRequest is submitted to an authorized editor/tool endpoint with
// explicit optimistic revision & anchor binding.
type CollabPatchRequest struct {
	ViewID           string
	NavEpoch         uint64
	Origin           string
	ObjectID         string
	ExpectedRevision string
	AnchorID         string
	OriginalExcerpt  string
	ProposedText     string
	PersistSave      bool
}

// CollabPatchReceipt is the atomic outcome returned by a CollabPatchTarget.
type CollabPatchReceipt struct {
	Applied         bool
	Saved           bool
	NewRevision     string
	SavedRevision   string
	CurrentRevision string
	CurrentText     string
	AnchorValid     bool
	ConflictReason  CollabConflictReason
	ErrorMessage    string
}

// CollabPatchTarget abstracts a collaborative editor or MCP/internal write
// adapter supporting optimistic concurrency checks.
type CollabPatchTarget interface {
	Capabilities() CollabWriteCapability
	Authorized(viewID string, navEpoch uint64, origin, objectID string) bool
	ApplyScopedPatch(ctx context.Context, req CollabPatchRequest) (CollabPatchReceipt, error)
}

// CollabApplyRequest requests applying a model-generated edit proposal against
// a previously frozen App Context target.
type CollabApplyRequest struct {
	RequestID                string
	Caller                   ContextCallerScope
	Target                   CollabPatchTarget
	ObjectID                 string // optional assertion; must match frozen target if set
	ExpectedRevisionOverride string // used only on explicit master rebase
	OriginalExcerpt          string
	ProposedText             string
	PersistSave              bool
	IndependentObjectAuth    bool // true only when caller holds independent business object auth after view close (app-context.md §4.4)
}

// CollabApplyResult is the structured, user-facing outcome of ApplyProposal or
// ResolveConflict.
type CollabApplyResult struct {
	Status            CollabWriteStatus
	ConflictID        string
	ConflictReason    CollabConflictReason
	UserMessage       string
	ObjectID          string
	ViewID            string
	AnchorID          string
	ExpectedRevision  string
	CurrentRevision   string
	NewRevision       string
	Saved             bool
	SavedRevision     string
	DraftPreserved    bool
	UnifiedDiff       string
	ResolutionOptions []CollabResolutionAction
}

// CollabResolveRequest carries the master's explicit decision on a pending
// collaborative conflict.
type CollabResolveRequest struct {
	ConflictID      string
	Action          CollabResolutionAction
	Caller          ContextCallerScope
	RebasedRevision string
	RebasedProposal string
	PersistSave     bool
}

type pendingConflictRecord struct {
	id         string
	req        CollabApplyRequest
	frozen     *FrozenAppTarget
	currentRev string
	currentTxt string
	diff       string
	resolving  bool
	resolved   bool
	createdAt  time.Time
}

// CollabEditMetrics tracks collaborative apply/conflict/protection counters.
type CollabEditMetrics struct {
	ApplyAttempts        int
	AppliedToDraftCount  int
	SavedCount           int
	SuggestionOnlyCount  int
	ConflictCount        int
	TargetInvalidCount   int
	DraftPreservedCount  int
	RebaseSucceededCount int
}

// CollabEditCoordinator enforces two-phase target verification, optimistic
// revision checking, dirty-draft preservation, and honest draft-vs-saved
// receipts on top of AppContextCoordinator (app-context.md §5, V2-17, V2-18).
type CollabEditCoordinator struct {
	mu        sync.Mutex
	ctxCoord  *AppContextCoordinator
	nextSeq   uint64
	conflicts map[string]*pendingConflictRecord
	metrics   CollabEditMetrics
	nowFn     func() time.Time
}

// NewCollabEditCoordinator constructs a CollabEditCoordinator bound to ctxCoord.
func NewCollabEditCoordinator(ctxCoord *AppContextCoordinator) *CollabEditCoordinator {
	return &CollabEditCoordinator{
		ctxCoord:  ctxCoord,
		conflicts: make(map[string]*pendingConflictRecord),
		nowFn:     time.Now,
	}
}

// ApplyProposal validates target freshness, write capability, authorization,
// and optimistic revision before mutating anything. Never silently overwrites
// unsaved human edits and never claims "saved" without an explicit save receipt.
func (c *CollabEditCoordinator) ApplyProposal(ctx context.Context, req CollabApplyRequest) (*CollabApplyResult, error) {
	if req.Caller != "" && req.Caller != ContextCallerMainTurn {
		return nil, ErrAppContextCallerForbidden
	}
	if c.ctxCoord == nil {
		return nil, ErrAppContextUnavailable
	}
	frozen, ok := c.ctxCoord.FrozenTarget(req.RequestID)
	if !ok || frozen == nil || frozen.Released {
		c.bumpMetric(func(m *CollabEditMetrics) { m.ApplyAttempts++; m.TargetInvalidCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:         CollabStatusTargetInvalid,
			ConflictReason: ConflictViewReloadedOrClosed,
			UserMessage:    "目标尚未固定或已释放，未执行修改，请重新选择目标。",
			DraftPreserved: true,
			ResolutionOptions: []CollabResolutionAction{
				ResolutionKeepLocalDraft,
				ResolutionApplyAsSuggestion,
			},
		}, nil
	}
	return c.applyProposalAgainstFrozen(ctx, frozen, req)
}

func (c *CollabEditCoordinator) applyProposalAgainstFrozen(ctx context.Context, frozen *FrozenAppTarget, req CollabApplyRequest) (*CollabApplyResult, error) {
	if req.Caller != "" && req.Caller != ContextCallerMainTurn {
		return nil, ErrAppContextCallerForbidden
	}
	if c.ctxCoord == nil {
		return nil, ErrAppContextUnavailable
	}

	c.mu.Lock()
	c.metrics.ApplyAttempts++
	c.mu.Unlock()

	if frozen == nil {
		c.bumpMetric(func(m *CollabEditMetrics) { m.TargetInvalidCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:         CollabStatusTargetInvalid,
			ConflictReason: ConflictViewReloadedOrClosed,
			UserMessage:    "目标尚未固定或已释放，未执行修改，请重新选择目标。",
			DraftPreserved: true,
			ResolutionOptions: []CollabResolutionAction{
				ResolutionKeepLocalDraft,
				ResolutionApplyAsSuggestion,
			},
		}, nil
	}

	// Guard against silent object drift (V2-17).
	if targetObj := strings.TrimSpace(req.ObjectID); targetObj != "" && frozen.ObjectID != "" && targetObj != frozen.ObjectID {
		c.bumpMetric(func(m *CollabEditMetrics) { m.TargetInvalidCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:         CollabStatusTargetInvalid,
			ConflictReason: ConflictTargetDrift,
			UserMessage:    fmt.Sprintf("请求对象 (%s) 与已固定目标 (%s) 不一致，拒绝漂移写入。", targetObj, frozen.ObjectID),
			ObjectID:       frozen.ObjectID,
			ViewID:         frozen.ViewID,
			AnchorID:       frozen.SelectionAnchor,
			DraftPreserved: true,
			ResolutionOptions: []CollabResolutionAction{
				ResolutionKeepLocalDraft,
				ResolutionApplyAsSuggestion,
			},
		}, nil
	}

	// Re-verify live view binding unless caller explicitly holds independent object auth (app-context.md §4.4).
	if !req.IndependentObjectAuth {
		if frozen.ViewInvalidated || c.ctxCoord.verifyLiveBinding(frozen.ViewID, frozen.NavEpoch, frozen.Origin) != nil {
			diff := BuildUnifiedDiff("原选区", "建议修改", req.OriginalExcerpt, req.ProposedText)
			c.bumpMetric(func(m *CollabEditMetrics) { m.TargetInvalidCount++; m.DraftPreservedCount++ })
			return &CollabApplyResult{
				Status:            CollabStatusTargetInvalid,
				ConflictReason:    ConflictViewReloadedOrClosed,
				UserMessage:       "原视图已重载、换源或关闭，未修改任何内容；请重新定位或仅采纳建议差异。",
				ObjectID:          frozen.ObjectID,
				ViewID:            frozen.ViewID,
				AnchorID:          frozen.SelectionAnchor,
				ExpectedRevision:  firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision),
				DraftPreserved:    true,
				UnifiedDiff:       diff,
				ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion},
			}, nil
		}
	}

	// No write target or read-only target -> return suggestion only (app-context.md §5).
	if req.Target == nil || req.Target.Capabilities() == WriteCapNone {
		diff := BuildUnifiedDiff("原选区", "建议修改", req.OriginalExcerpt, req.ProposedText)
		c.bumpMetric(func(m *CollabEditMetrics) { m.SuggestionOnlyCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:            CollabStatusSuggestionOnly,
			UserMessage:       "已生成建议（当前视图仅支持只读观察，未改动草稿或文件）。",
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			ExpectedRevision:  firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision),
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionApplyAsSuggestion, ResolutionPreviewDiff, ResolutionKeepLocalDraft},
		}, nil
	}

	// Providing read-only App Context NEVER grants write permission (app-context.md §5).
	if !req.Target.Authorized(frozen.ViewID, frozen.NavEpoch, frozen.Origin, frozen.ObjectID) {
		diff := BuildUnifiedDiff("原选区", "建议修改", req.OriginalExcerpt, req.ProposedText)
		c.bumpMetric(func(m *CollabEditMetrics) { m.TargetInvalidCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:            CollabStatusTargetInvalid,
			ConflictReason:    ConflictUnauthorized,
			UserMessage:       "当前视图或对象未获准写入，已保留现稿并仅返回建议差异。",
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			ExpectedRevision:  firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision),
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion},
		}, nil
	}

	// Refuse silent whole-file overwrite or unrecognized capability — fail closed to protect unsaved edits (V2-18).
	if cap := req.Target.Capabilities(); cap != WriteCapScopedRevisionPatch {
		diff := BuildUnifiedDiff("当前稿件", "建议修改", req.OriginalExcerpt, req.ProposedText)
		conflictID := c.recordConflict(req, frozen, frozen.DraftRevision, req.OriginalExcerpt, diff)
		c.bumpMetric(func(m *CollabEditMetrics) { m.ConflictCount++; m.DraftPreservedCount++ })
		reason := ConflictUnsavedDraftInvisible
		msg := fmt.Sprintf("目标写入能力 (%q) 不支持版本校验局部写入，已保留主人现稿并生成差异建议。", cap)
		if cap == WriteCapWholeFileOverwriteOnly {
			reason = ConflictWholeFileOnly
			msg = "该工具仅支持整篇覆盖且无法保护未保存草稿，已保留主人现稿并生成差异建议。"
		}
		return &CollabApplyResult{
			Status:            CollabStatusConflict,
			ConflictID:        conflictID,
			ConflictReason:    reason,
			UserMessage:       msg,
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			ExpectedRevision:  firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision),
			CurrentRevision:   frozen.DraftRevision,
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion},
		}, nil
	}

	// Block mutating writes on UniversalFallback or non-revision freeze modes:
	// without an authoritative App Context provider, unsaved in-page drafts are
	// invisible and must never be overwritten (app-context.md §5-6, V2-18).
	if frozen.UniversalFallback || !frozen.ProviderUsed ||
		frozen.Need == AppContextNeedReferenceOnly || frozen.Need == AppContextNeedUniversalSelection {
		diff := BuildUnifiedDiff("当前稿件", "建议修改", req.OriginalExcerpt, req.ProposedText)
		conflictID := c.recordConflict(req, frozen, frozen.DraftRevision, req.OriginalExcerpt, diff)
		c.bumpMetric(func(m *CollabEditMetrics) { m.ConflictCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:            CollabStatusConflict,
			ConflictID:        conflictID,
			ConflictReason:    ConflictUnsavedDraftInvisible,
			UserMessage:       "当前目标处于通用只读观察或未接入业务版本上下文，无法核实未保存草稿，已保留主人现稿并仅生成差异建议。",
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			ExpectedRevision:  firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision),
			CurrentRevision:   frozen.DraftRevision,
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion},
		}, nil
	}

	// Require an explicit verifiable expected revision before patching (V2-18).
	expectedRev := strings.TrimSpace(firstNonEmpty(req.ExpectedRevisionOverride, frozen.DraftRevision))
	if expectedRev == "" {
		diff := BuildUnifiedDiff("当前稿件", "建议修改", req.OriginalExcerpt, req.ProposedText)
		conflictID := c.recordConflict(req, frozen, "", req.OriginalExcerpt, diff)
		c.bumpMetric(func(m *CollabEditMetrics) { m.ConflictCount++; m.DraftPreservedCount++ })
		return &CollabApplyResult{
			Status:            CollabStatusConflict,
			ConflictID:        conflictID,
			ConflictReason:    ConflictMissingExpectedRevision,
			UserMessage:       "无法核实当前草稿版本，已保留主人现稿；请查看差异或重新定位后再应用。",
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion},
		}, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	receipt, err := req.Target.ApplyScopedPatch(ctx, CollabPatchRequest{
		ViewID:           frozen.ViewID,
		NavEpoch:         frozen.NavEpoch,
		Origin:           frozen.Origin,
		ObjectID:         frozen.ObjectID,
		ExpectedRevision: expectedRev,
		AnchorID:         frozen.SelectionAnchor,
		OriginalExcerpt:  req.OriginalExcerpt,
		ProposedText:     req.ProposedText,
		PersistSave:      req.PersistSave,
	})
	if err != nil {
		return nil, err
	}

	if !receipt.Applied {
		reason := receipt.ConflictReason
		if reason == ConflictNone {
			if !receipt.AnchorValid && receipt.CurrentRevision == expectedRev {
				reason = ConflictAnchorInvalidated
			} else {
				reason = ConflictRevisionMismatch
			}
		}
		baseText := receipt.CurrentText
		if baseText == "" {
			baseText = req.OriginalExcerpt
		}
		diff := BuildUnifiedDiff(
			fmt.Sprintf("当前现稿 (rev %s)", firstNonEmpty(receipt.CurrentRevision, "unknown")),
			"建议修改",
			baseText,
			req.ProposedText,
		)
		conflictID := c.recordConflict(req, frozen, receipt.CurrentRevision, baseText, diff)
		c.bumpMetric(func(m *CollabEditMetrics) { m.ConflictCount++; m.DraftPreservedCount++ })

		options := []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionPreviewDiff, ResolutionApplyAsSuggestion}
		if reason == ConflictRevisionMismatch && strings.TrimSpace(receipt.CurrentRevision) != "" {
			options = append(options, ResolutionRebaseAndReapply)
		}
		msg := strings.TrimSpace(receipt.ErrorMessage)
		if msg == "" {
			switch reason {
			case ConflictAnchorInvalidated:
				msg = "原选区节点已被替换或移除，已保留主人现稿，请重新定位或查看差异。"
			case ConflictUnsavedDraftInvisible:
				msg = "无法读取未保存草稿内容，已保留现稿并退回建议差异。"
			default:
				msg = fmt.Sprintf("检测到版本冲突（预期 %s，当前 %s），已保留主人现稿并生成差异。", expectedRev, receipt.CurrentRevision)
			}
		}
		return &CollabApplyResult{
			Status:            CollabStatusConflict,
			ConflictID:        conflictID,
			ConflictReason:    reason,
			UserMessage:       msg,
			ObjectID:          frozen.ObjectID,
			ViewID:            frozen.ViewID,
			AnchorID:          frozen.SelectionAnchor,
			ExpectedRevision:  expectedRev,
			CurrentRevision:   receipt.CurrentRevision,
			DraftPreserved:    true,
			UnifiedDiff:       diff,
			ResolutionOptions: options,
		}, nil
	}

	// Honest draft vs saved receipt (app-context.md §5, V2-17):
	// NEVER report CollabStatusSaved unless the target returned an explicit save receipt!
	if receipt.Saved && strings.TrimSpace(receipt.SavedRevision) != "" {
		c.bumpMetric(func(m *CollabEditMetrics) { m.SavedCount++ })
		return &CollabApplyResult{
			Status:           CollabStatusSaved,
			UserMessage:      fmt.Sprintf("已保存（版本 %s）。", receipt.SavedRevision),
			ObjectID:         frozen.ObjectID,
			ViewID:           frozen.ViewID,
			AnchorID:         frozen.SelectionAnchor,
			ExpectedRevision: expectedRev,
			CurrentRevision:  receipt.NewRevision,
			NewRevision:      receipt.NewRevision,
			Saved:            true,
			SavedRevision:    receipt.SavedRevision,
		}, nil
	}

	c.bumpMetric(func(m *CollabEditMetrics) { m.AppliedToDraftCount++ })
	return &CollabApplyResult{
		Status:           CollabStatusAppliedToDraft,
		UserMessage:      fmt.Sprintf("已应用到草稿（草稿版本 %s，尚未保存）。", receipt.NewRevision),
		ObjectID:         frozen.ObjectID,
		ViewID:           frozen.ViewID,
		AnchorID:         frozen.SelectionAnchor,
		ExpectedRevision: expectedRev,
		CurrentRevision:  receipt.NewRevision,
		NewRevision:      receipt.NewRevision,
		Saved:            false,
	}, nil
}

// ResolveConflict executes the master's explicit resolution choice for a
// pending collaborative editing conflict.
func (c *CollabEditCoordinator) ResolveConflict(ctx context.Context, req CollabResolveRequest) (*CollabApplyResult, error) {
	if req.Caller != "" && req.Caller != ContextCallerMainTurn {
		return nil, ErrAppContextCallerForbidden
	}

	c.mu.Lock()
	rec, ok := c.conflicts[req.ConflictID]
	if !ok || rec == nil {
		c.mu.Unlock()
		return nil, ErrCollabConflictNotFound
	}
	if (rec.resolved || rec.resolving) && req.Action != ResolutionPreviewDiff {
		c.mu.Unlock()
		return nil, ErrCollabConflictResolved
	}
	switch req.Action {
	case ResolutionKeepLocalDraft, ResolutionApplyAsSuggestion:
		// Atomically claim terminal resolution under c.mu so concurrent calls cannot both succeed.
		rec.resolved = true
	case ResolutionRebaseAndReapply:
		rec.resolving = true
	}
	recCopy := *rec
	recCopy.frozen = rec.frozen.Clone()
	c.mu.Unlock()

	if req.Action == ResolutionRebaseAndReapply {
		defer func() {
			c.mu.Lock()
			if r, exists := c.conflicts[recCopy.id]; exists {
				r.resolving = false
			}
			c.mu.Unlock()
		}()
	}

	switch req.Action {
	case ResolutionPreviewDiff:
		return &CollabApplyResult{
			Status:            CollabStatusConflict,
			ConflictID:        recCopy.id,
			UserMessage:       "正在预览现稿与建议差异（未执行任何写入）。",
			ObjectID:          recCopy.frozen.ObjectID,
			ViewID:            recCopy.frozen.ViewID,
			AnchorID:          recCopy.frozen.SelectionAnchor,
			CurrentRevision:   recCopy.currentRev,
			DraftPreserved:    true,
			UnifiedDiff:       recCopy.diff,
			ResolutionOptions: []CollabResolutionAction{ResolutionKeepLocalDraft, ResolutionRebaseAndReapply, ResolutionApplyAsSuggestion},
		}, nil

	case ResolutionKeepLocalDraft:
		return &CollabApplyResult{
			Status:          CollabStatusSuggestionOnly,
			ConflictID:      recCopy.id,
			UserMessage:     "已保留主人当前现稿，未应用变更。",
			ObjectID:        recCopy.frozen.ObjectID,
			ViewID:          recCopy.frozen.ViewID,
			CurrentRevision: recCopy.currentRev,
			DraftPreserved:  true,
		}, nil

	case ResolutionApplyAsSuggestion:
		return &CollabApplyResult{
			Status:          CollabStatusSuggestionOnly,
			ConflictID:      recCopy.id,
			UserMessage:     "已转为只读建议卡片（主人现稿未改动）。",
			ObjectID:        recCopy.frozen.ObjectID,
			ViewID:          recCopy.frozen.ViewID,
			CurrentRevision: recCopy.currentRev,
			DraftPreserved:  true,
			UnifiedDiff:     recCopy.diff,
		}, nil

	case ResolutionRebaseAndReapply:
		rebasedRev := strings.TrimSpace(req.RebasedRevision)
		if rebasedRev == "" {
			return nil, errors.New("explicit rebased revision is required to reapply")
		}
		if strings.TrimSpace(req.RebasedProposal) == "" {
			return nil, errors.New("explicit rebased proposal is required to reapply")
		}
		if recCopy.frozen == nil {
			return nil, ErrAppContextNotFound
		}
		nextReq := recCopy.req
		nextReq.Caller = req.Caller
		nextReq.ExpectedRevisionOverride = rebasedRev
		nextReq.ProposedText = req.RebasedProposal
		if recCopy.currentTxt != "" {
			nextReq.OriginalExcerpt = recCopy.currentTxt
		}
		nextReq.PersistSave = req.PersistSave
		res, err := c.applyProposalAgainstFrozen(ctx, recCopy.frozen, nextReq)
		if err != nil {
			return nil, err
		}
		switch res.Status {
		case CollabStatusAppliedToDraft, CollabStatusSaved:
			c.markConflictResolved(recCopy.id)
			c.bumpMetric(func(m *CollabEditMetrics) { m.RebaseSucceededCount++ })
		case CollabStatusConflict:
			// A fresh conflict record supersedes the old one so stale conflicts cannot be double-resolved.
			if res.ConflictID != "" && res.ConflictID != recCopy.id {
				c.markConflictResolved(recCopy.id)
			}
		}
		return res, nil

	default:
		return nil, fmt.Errorf("unsupported conflict resolution action %q", req.Action)
	}
}

// Metrics returns a copy of collaborative editing counters.
func (c *CollabEditCoordinator) Metrics() CollabEditMetrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metrics
}

func (c *CollabEditCoordinator) recordConflict(req CollabApplyRequest, frozen *FrozenAppTarget, currentRev, currentTxt, diff string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	id := fmt.Sprintf("conflict-%d", c.nextSeq)
	c.conflicts[id] = &pendingConflictRecord{
		id:         id,
		req:        req,
		frozen:     frozen.Clone(),
		currentRev: currentRev,
		currentTxt: currentTxt,
		diff:       diff,
		createdAt:  c.nowFn(),
	}
	return id
}

func (c *CollabEditCoordinator) markConflictResolved(id string) {
	c.mu.Lock()
	if rec, ok := c.conflicts[id]; ok {
		rec.resolved = true
	}
	c.mu.Unlock()
}

func (c *CollabEditCoordinator) bumpMetric(fn func(*CollabEditMetrics)) {
	c.mu.Lock()
	fn(&c.metrics)
	c.mu.Unlock()
}

const maxDiffLinesPerSide = 512

// BuildUnifiedDiff builds a deterministic, bounded line-level unified diff
// between baseText and proposedText without external dependencies. Inputs are
// capped at maxDiffLinesPerSide lines per side so untrusted large payloads
// cannot trigger unbounded O(m*n) memory allocation.
func BuildUnifiedDiff(baseLabel, proposedLabel, baseText, proposedText string) string {
	if baseLabel == "" {
		baseLabel = "current"
	}
	if proposedLabel == "" {
		proposedLabel = "proposed"
	}
	a := splitDiffLines(baseText)
	b := splitDiffLines(proposedText)
	truncated := false
	if len(a) > maxDiffLinesPerSide {
		a = a[:maxDiffLinesPerSide]
		truncated = true
	}
	if len(b) > maxDiffLinesPerSide {
		b = b[:maxDiffLinesPerSide]
		truncated = true
	}

	// Compute LCS table for concise, accurate line diffing.
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", baseLabel, proposedLabel)
	i, j := 0, 0
	for i < m || j < n {
		switch {
		case i < m && j < n && a[i] == b[j]:
			out.WriteString(" " + a[i] + "\n")
			i++
			j++
		case j < n && (i == m || dp[i][j+1] >= dp[i+1][j]):
			out.WriteString("+" + b[j] + "\n")
			j++
		default:
			out.WriteString("-" + a[i] + "\n")
			i++
		}
	}
	if truncated {
		fmt.Fprintf(&out, "... (diff truncated at %d lines per side)\n", maxDiffLinesPerSide)
	}
	return strings.TrimRight(out.String(), "\n")
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Split(norm, "\n")
}
