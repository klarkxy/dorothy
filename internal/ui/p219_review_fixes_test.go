package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// originalExcerptCapturingTarget wraps editorTargetAdapter to record the exact
// CollabPatchRequest passed to ApplyScopedPatch (including OriginalExcerpt).
type originalExcerptCapturingTarget struct {
	editorTargetAdapter
	mu       sync.Mutex
	lastReq  CollabPatchRequest
	hasCalls bool
}

func (c *originalExcerptCapturingTarget) ApplyScopedPatch(ctx context.Context, req CollabPatchRequest) (CollabPatchReceipt, error) {
	c.mu.Lock()
	c.lastReq = req
	c.hasCalls = true
	c.mu.Unlock()
	return c.editorTargetAdapter.ApplyScopedPatch(ctx, req)
}

func TestP219_PR62BlockingReviewFixes(t *testing.T) {
	t.Run("cross_object_drift_and_fail_closed_allowlists", func(t *testing.T) {
		// 1. Highlight-and-blur flow (ExplicitQuote == nil, pinned.ObjectID == "doc:article-a"):
		// provider returning "doc:article-b" must fail closed with ErrAppContextTargetInvalidated.
		st, _, _, tsHost, ctxCoord, _, _, _, _ := setupP219WritingHarness(t, false)
		sb := st.Sidebar()
		b, _ := sb.BindingFor("ext-writer")
		if err := tsHost.ConfigureViewGrant(TSBridgeGrant{
			ViewID:         b.ViewID,
			Origin:         b.Origin,
			Enabled:        true,
			AllowedMethods: map[BridgeMethod]bool{BridgeMethodContextProvide: true},
			AllowedObjects: map[string]bool{"doc:article-a": true, "doc:article-b": true},
		}); err != nil {
			t.Fatalf("ConfigureViewGrant: %v", err)
		}

		var respObj atomic.Value
		respObj.Store("doc:article-b")
		if _, err := tsHost.RegisterContextProvider(b.ViewID, b.NavEpoch, b.Origin, b.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
			return ContextQueryResponse{
				Status:    "ok",
				Object:    respObj.Load().(string),
				Revision:  "4",
				Selection: "para-1",
			}, nil
		}); err != nil {
			t.Fatalf("RegisterContextProvider: %v", err)
		}

		if _, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-drift-no-quote",
			MessageText:      "改一下这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		}); !errors.Is(err, ErrAppContextTargetInvalidated) {
			t.Fatalf("expected ErrAppContextTargetInvalidated on cross-object drift without ExplicitQuote, got %v", err)
		}
		if _, stored := ctxCoord.FrozenTarget("req-drift-no-quote"); stored {
			t.Fatal("drifted target must not be stored")
		}

		// 2. Empty qRes.Object must fail closed when pinned.ObjectID != "" (and when AllowedObjects is set).
		respObj.Store("")
		if _, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-empty-obj-with-allowlist",
			MessageText:      "改一下这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		}); !errors.Is(err, ErrViewObjectForbidden) && !errors.Is(err, ErrAppContextTargetInvalidated) {
			t.Fatalf("expected fail-closed error on empty qRes.Object, got %v", err)
		}

		// 3. Empty qRes.Object must ALSO fail closed when neither GrantedObjects nor AllowedObjects is configured.
		snap := sampleSnapshot()
		stOpen := NewState(newFakeBridge(snap))
		stOpen.SetWebViewBackend(NewFakeWebViewBackend())
		t.Cleanup(stOpen.Shutdown)
		sbOpen := stOpen.Sidebar()
		tsOpen := NewTSBridgeHost(TSBridgeHostOptions{Sidebar: sbOpen, State: stOpen})
		proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
		if _, err := sbOpen.OpenExternalApp(SideAppDescriptor{
			AppID:  "ext-open",
			Title:  "Open App",
			Origin: "https://open.sample.invalid",
		}, proj, false); err != nil {
			t.Fatalf("OpenExternalApp open: %v", err)
		}
		bOpen, _ := sbOpen.BindingFor("ext-open")
		if err := tsOpen.ConfigureViewGrant(TSBridgeGrant{
			ViewID:         bOpen.ViewID,
			Origin:         bOpen.Origin,
			Enabled:        true,
			AllowedMethods: map[BridgeMethod]bool{BridgeMethodContextProvide: true},
		}); err != nil {
			t.Fatalf("ConfigureViewGrant open: %v", err)
		}
		if _, err := tsOpen.RegisterContextProvider(bOpen.ViewID, bOpen.NavEpoch, bOpen.Origin, bOpen.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
			return ContextQueryResponse{Status: "ok", Object: "", Revision: "1"}, nil
		}); err != nil {
			t.Fatalf("RegisterContextProvider open: %v", err)
		}
		if _, err := sbOpen.Observer().RecordLocalFocus("ext-open", LocalFocusInput{
			ControlKind: ControlContentEditable,
			Role:        "textbox",
			NodeID:      "p1",
		}); err != nil {
			t.Fatalf("RecordLocalFocus open: %v", err)
		}
		ctxOpen := NewAppContextCoordinator(AppContextCoordinatorOptions{
			Sidebar:  sbOpen,
			Observer: sbOpen.Observer(),
			TSBridge: tsOpen,
		})
		if _, err := ctxOpen.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-empty-obj-no-allowlist",
			MessageText:      "改这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		}); !errors.Is(err, ErrAppContextTargetInvalidated) {
			t.Fatalf("expected ErrAppContextTargetInvalidated when provider returns empty Object, got %v", err)
		}

		// 4. SideAppDescriptor.GrantedObjects enforced fail-closed on reference_only, universal_selection, and universal_fallback.
		_, _, _, _, ctxCoordNoProv, _, _, _, _ := setupP219WritingHarness(t, false)
		// Set pinned ObjectID to empty -> must fail closed against GrantedObjects.
		if _, err := ctxCoordNoProv.observer.RecordLocalFocus("ext-writer", LocalFocusInput{
			ControlKind:   ControlContentEditable,
			Role:          "textbox",
			ObjectID:      "",
			NodeID:        "para-2",
			SelectionKind: SelectionRange,
		}); err != nil {
			t.Fatalf("RecordLocalFocus empty obj: %v", err)
		}
		for _, need := range []AppContextRequirement{
			AppContextNeedReferenceOnly,
			AppContextNeedUniversalSelection,
			AppContextNeedBusinessRevision, // falls back to UniversalFallback without provider
		} {
			if _, err := ctxCoordNoProv.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
				RequestID:        "req-empty-granted-" + string(need),
				MessageText:      "看这里",
				Source:           TriggerMasterMessage,
				Need:             need,
				AutoDetectDeixis: true,
			}); !errors.Is(err, ErrViewObjectForbidden) {
				t.Fatalf("need=%s: expected ErrViewObjectForbidden on empty ObjectID with GrantedObjects, got %v", need, err)
			}
		}

		// 5. TSBridgeGrant.AllowedObjects enforced even when SideAppDescriptor.GrantedObjects is empty.
		if err := tsOpen.ConfigureViewGrant(TSBridgeGrant{
			ViewID:         bOpen.ViewID,
			Origin:         bOpen.Origin,
			Enabled:        true,
			AllowedMethods: map[BridgeMethod]bool{BridgeMethodContextProvide: true},
			AllowedObjects: map[string]bool{"doc:allowed-only": true},
		}); err != nil {
			t.Fatalf("ConfigureViewGrant scoped open: %v", err)
		}
		if _, err := tsOpen.RegisterContextProvider(bOpen.ViewID, bOpen.NavEpoch, bOpen.Origin, bOpen.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
			return ContextQueryResponse{Status: "ok", Object: "doc:secret-other", Revision: "2"}, nil
		}); err != nil {
			t.Fatalf("RegisterContextProvider scoped open: %v", err)
		}
		// Direct QueryViewContext must reject ungranted request object and ungranted response object.
		if _, status, err := tsOpen.QueryViewContext(context.Background(), bOpen.ViewID, ContextQueryRequest{
			Kind:   ContextQuerySummary,
			Object: "doc:secret-other",
		}); status != BridgeStatusDenied || !errors.Is(err, ErrViewObjectForbidden) {
			t.Fatalf("QueryViewContext must reject ungranted req.Object, got status=%q err=%v", status, err)
		}
		if _, status, err := tsOpen.QueryViewContext(context.Background(), bOpen.ViewID, ContextQueryRequest{
			Kind: ContextQuerySummary,
		}); status != BridgeStatusDenied || !errors.Is(err, ErrViewObjectForbidden) {
			t.Fatalf("QueryViewContext must reject ungranted res.Object, got status=%q err=%v", status, err)
		}
		// FreezeTargetForRequest must enforce TSBridgeGrant.AllowedObjects in reference_only too.
		if _, err := sbOpen.Observer().RecordLocalFocus("ext-open", LocalFocusInput{
			ControlKind: ControlContentEditable,
			Role:        "textbox",
			ObjectID:    "doc:secret-other",
			NodeID:      "p1",
		}); err != nil {
			t.Fatalf("RecordLocalFocus secret-other: %v", err)
		}
		if _, err := ctxOpen.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-bridge-allow-ref",
			MessageText:      "看这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedReferenceOnly,
			AutoDetectDeixis: true,
		}); !errors.Is(err, ErrViewObjectForbidden) {
			t.Fatalf("expected ErrViewObjectForbidden from TSBridgeGrant.AllowedObjects in reference_only, got %v", err)
		}
	})

	t.Run("universal_fallback_and_non_revision_modes_block_mutating_writes", func(t *testing.T) {
		// 1. UniversalFallback (no provider, DOM probe populated DraftRevision="15") with a live
		// WriteCapScopedRevisionPatch target must NOT execute ApplyScopedPatch.
		_, _, _, _, ctxNoProv, collabNoProv, edNoProv, _, _ := setupP219WritingHarness(t, false)
		fbFrozen, err := ctxNoProv.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-fb-no-write",
			MessageText:      "帮我改写这段",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		})
		if err != nil {
			t.Fatalf("FreezeTargetForRequest fallback: %v", err)
		}
		if !fbFrozen.UniversalFallback || fbFrozen.ProviderUsed || fbFrozen.DraftRevision == "" {
			t.Fatalf("expected UniversalFallback with DOM DraftRevision, got %+v", fbFrozen)
		}
		fbRes, err := collabNoProv.ApplyProposal(context.Background(), CollabApplyRequest{
			RequestID:                fbFrozen.RequestID,
			Caller:                   ContextCallerMainTurn,
			Target:                   editorTargetAdapter{ed: edNoProv},
			ExpectedRevisionOverride: "15",
			OriginalExcerpt:          "原始草稿",
			ProposedText:             "不应直接写入的提案",
		})
		if err != nil {
			t.Fatalf("ApplyProposal on UniversalFallback: %v", err)
		}
		if fbRes.Status != CollabStatusConflict || fbRes.ConflictReason != ConflictUnsavedDraftInvisible || !fbRes.DraftPreserved || fbRes.UnifiedDiff == "" {
			t.Fatalf("expected ConflictUnsavedDraftInvisible preserving draft, got %+v", fbRes)
		}
		if edNoProv.WriteCalls() != 0 {
			t.Fatalf("UniversalFallback must execute 0 target writes, got %d", edNoProv.WriteCalls())
		}

		// 2. Reference-only and universal-selection freeze modes (ProviderUsed == false) must also block writes.
		_, _, _, _, ctxWithProv, collabWithProv, edWithProv, _, _ := setupP219WritingHarness(t, true)
		for _, need := range []AppContextRequirement{AppContextNeedReferenceOnly, AppContextNeedUniversalSelection} {
			f, err := ctxWithProv.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
				RequestID:        "req-nonrev-" + string(need),
				MessageText:      "改这里",
				Source:           TriggerMasterMessage,
				Need:             need,
				AutoDetectDeixis: true,
			})
			if err != nil {
				t.Fatalf("FreezeTargetForRequest %s: %v", need, err)
			}
			res, err := collabWithProv.ApplyProposal(context.Background(), CollabApplyRequest{
				RequestID:       f.RequestID,
				Caller:          ContextCallerMainTurn,
				Target:          editorTargetAdapter{ed: edWithProv},
				OriginalExcerpt: "原稿",
				ProposedText:    "不应写入",
			})
			if err != nil {
				t.Fatalf("ApplyProposal %s: %v", need, err)
			}
			if res.Status != CollabStatusConflict || res.ConflictReason != ConflictUnsavedDraftInvisible || !res.DraftPreserved {
				t.Fatalf("need=%s: expected ConflictUnsavedDraftInvisible, got %+v", need, res)
			}
		}
		if edWithProv.WriteCalls() != 0 {
			t.Fatalf("non-revision freeze modes must execute 0 target writes, got %d", edWithProv.WriteCalls())
		}
	})

	t.Run("rebase_after_turn_end_release_and_require_explicit_proposal", func(t *testing.T) {
		st, _, _, _, ctxCoord, collabCoord, ed, _, _ := setupP219WritingHarness(t, true)
		capturingTarget := &originalExcerptCapturingTarget{editorTargetAdapter: editorTargetAdapter{ed: ed}}

		frozen, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-release-rebase",
			MessageText:      "润色这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		})
		if err != nil {
			t.Fatalf("FreezeTargetForRequest: %v", err)
		}

		const humanNewDraft = "第二段：主人刚刚写完的新内容，绝不能被旧提案覆盖！"
		ed.HumanEdit("doc:article-a", "para-2", humanNewDraft, "16")

		confRes, err := collabCoord.ApplyProposal(context.Background(), CollabApplyRequest{
			RequestID:       frozen.RequestID,
			Caller:          ContextCallerMainTurn,
			Target:          capturingTarget,
			OriginalExcerpt: "第二段：旧版 15 原文",
			ProposedText:    "第二段：旧版 15 提案",
		})
		if err != nil || confRes.Status != CollabStatusConflict {
			t.Fatalf("expected conflict, res=%+v err=%v", confRes, err)
		}

		// Turn ends -> ReleaseRequest deletes ctxCoord.frozen[requestID].
		ctxCoord.ReleaseRequest(frozen.RequestID)
		if _, stillActive := ctxCoord.FrozenTarget(frozen.RequestID); stillActive {
			t.Fatal("expected FrozenTarget to be released")
		}

		// 1. Omitted RebasedProposal must be rejected without clobbering human's newer draft.
		writesBefore := ed.WriteCalls()
		if _, err := collabCoord.ResolveConflict(context.Background(), CollabResolveRequest{
			ConflictID:      confRes.ConflictID,
			Action:          ResolutionRebaseAndReapply,
			RebasedRevision: "16",
			RebasedProposal: "",
		}); err == nil {
			t.Fatal("expected error when RebasedProposal is omitted")
		}
		// 2. Omitted RebasedRevision must also be rejected.
		if _, err := collabCoord.ResolveConflict(context.Background(), CollabResolveRequest{
			ConflictID:      confRes.ConflictID,
			Action:          ResolutionRebaseAndReapply,
			RebasedRevision: "",
			RebasedProposal: "新提案",
		}); err == nil {
			t.Fatal("expected error when RebasedRevision is omitted")
		}
		if ed.WriteCalls() != writesBefore || ed.Paragraph("doc:article-a", "para-2") != humanNewDraft {
			t.Fatalf("omitted rebase params unexpectedly mutated draft: writes=%d text=%q", ed.WriteCalls(), ed.Paragraph("doc:article-a", "para-2"))
		}

		// 3. Explicit RebasedRevision + RebasedProposal succeeds EVEN AFTER ReleaseRequest,
		// and updates OriginalExcerpt to the conflict's currentTxt (humanNewDraft).
		rebasedRes, err := collabCoord.ResolveConflict(context.Background(), CollabResolveRequest{
			ConflictID:      confRes.ConflictID,
			Action:          ResolutionRebaseAndReapply,
			RebasedRevision: "16",
			RebasedProposal: "第二段：结合主人新内容重基后的定稿。",
		})
		if err != nil {
			t.Fatalf("ResolveConflict rebase after ReleaseRequest failed: %v", err)
		}
		if rebasedRes.Status != CollabStatusAppliedToDraft || rebasedRes.NewRevision != "17" {
			t.Fatalf("expected AppliedToDraft rev 17 after ReleaseRequest, got %+v", rebasedRes)
		}
		capturingTarget.mu.Lock()
		gotOrigExcerpt := capturingTarget.lastReq.OriginalExcerpt
		capturingTarget.mu.Unlock()
		if gotOrigExcerpt != humanNewDraft {
			t.Fatalf("expected rebased OriginalExcerpt=%q, got %q", humanNewDraft, gotOrigExcerpt)
		}

		// 4. If view is closed after ReleaseRequest, rebase still fails closed via live binding check.
		ed.HumanEdit("doc:article-a", "para-2", "rev 18 draft", "18")
		f2, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-release-close",
			MessageText:      "再改一下",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		})
		if err != nil {
			t.Fatalf("FreezeTargetForRequest f2: %v", err)
		}
		ed.HumanEdit("doc:article-a", "para-2", "rev 19 draft", "19")
		conf2, err := collabCoord.ApplyProposal(context.Background(), CollabApplyRequest{
			RequestID:    f2.RequestID,
			Caller:       ContextCallerMainTurn,
			Target:       capturingTarget,
			ProposedText: "stale proposal",
		})
		if err != nil || conf2.Status != CollabStatusConflict {
			t.Fatalf("expected conflict-2, res=%+v err=%v", conf2, err)
		}
		ctxCoord.ReleaseRequest(f2.RequestID)
		st.Sidebar().CloseApp("ext-writer")
		closedRebase, err := collabCoord.ResolveConflict(context.Background(), CollabResolveRequest{
			ConflictID:      conf2.ConflictID,
			Action:          ResolutionRebaseAndReapply,
			RebasedRevision: "19",
			RebasedProposal: "after close",
		})
		if err != nil {
			t.Fatalf("ResolveConflict after close: %v", err)
		}
		if closedRebase.Status != CollabStatusTargetInvalid || closedRebase.ConflictReason != ConflictViewReloadedOrClosed {
			t.Fatalf("expected ConflictViewReloadedOrClosed after view close, got %+v", closedRebase)
		}
	})

	t.Run("sanitize_source_tag_prevents_metadata_secret_leak", func(t *testing.T) {
		snap := sampleSnapshot()
		st := NewState(newFakeBridge(snap))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		t.Cleanup(st.Shutdown)

		sb := st.Sidebar()
		tsHost := NewTSBridgeHost(TSBridgeHostOptions{Sidebar: sb, State: st})
		proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
		if _, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:  "ext-meta-sec",
			Title:  "Meta Secret App",
			Origin: "https://meta.sample.invalid",
		}, proj, false); err != nil {
			t.Fatalf("OpenExternalApp: %v", err)
		}
		b, _ := sb.BindingFor("ext-meta-sec")
		if err := tsHost.ConfigureViewGrant(TSBridgeGrant{
			ViewID:         b.ViewID,
			Origin:         b.Origin,
			Enabled:        true,
			AllowedMethods: map[BridgeMethod]bool{BridgeMethodContextProvide: true},
		}); err != nil {
			t.Fatalf("ConfigureViewGrant: %v", err)
		}

		secretObjID := "doc:Bearer metaSecretToken999888"
		secretRev := "rev-sk-metaleak1234567890abcdef"
		if _, err := tsHost.RegisterContextProvider(b.ViewID, b.NavEpoch, b.Origin, b.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
			return ContextQueryResponse{
				Status:    "ok",
				Object:    secretObjID,
				Revision:  secretRev,
				Selection: "para-1",
				Text:      "普通正文不含密钥",
			}, nil
		}); err != nil {
			t.Fatalf("RegisterContextProvider: %v", err)
		}
		if _, err := sb.Observer().RecordLocalFocus("ext-meta-sec", LocalFocusInput{
			ControlKind:      ControlContentEditable,
			Role:             "textbox",
			ObjectID:         secretObjID,
			NodeID:           "para-1",
			DocumentRevision: secretRev,
			SelectionKind:    SelectionRange,
		}); err != nil {
			t.Fatalf("RecordLocalFocus: %v", err)
		}

		ctxCoord := NewAppContextCoordinator(AppContextCoordinatorOptions{
			Sidebar:  sb,
			Observer: sb.Observer(),
			TSBridge: tsHost,
		})

		// 1. reference_only path (app-ref:...)
		fRef, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-meta-ref",
			MessageText:      "查看这里",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedReferenceOnly,
			AutoDetectDeixis: true,
		})
		if err != nil {
			t.Fatalf("FreezeTargetForRequest ref: %v", err)
		}
		refOut, err := ctxCoord.ReadFrozenSegment(context.Background(), fRef.RequestID, ReadSegmentOptions{NeedExcerpt: false})
		if err != nil {
			t.Fatalf("ReadFrozenSegment ref: %v", err)
		}
		if !refOut.RedactedSecrets || strings.Contains(refOut.FencedForModel, "metaSecretToken999888") || strings.Contains(refOut.FencedForModel, "sk-metaleak1234567890abcdef") {
			t.Fatalf("secret leaked in reference_only FencedForModel: %+v", refOut)
		}

		// 2. app_context path (app-context:...@rev=...)
		fCtx, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
			RequestID:        "req-meta-ctx",
			MessageText:      "读这一段",
			Source:           TriggerMasterMessage,
			Need:             AppContextNeedBusinessRevision,
			AutoDetectDeixis: true,
		})
		if err != nil {
			t.Fatalf("FreezeTargetForRequest ctx: %v", err)
		}
		ctxOut, err := ctxCoord.ReadFrozenSegment(context.Background(), fCtx.RequestID, ReadSegmentOptions{NeedExcerpt: true})
		if err != nil {
			t.Fatalf("ReadFrozenSegment ctx: %v", err)
		}
		if !ctxOut.RedactedSecrets || strings.Contains(ctxOut.FencedForModel, "metaSecretToken999888") || strings.Contains(ctxOut.FencedForModel, "sk-metaleak1234567890abcdef") {
			t.Fatalf("secret leaked in app_context FencedForModel: %+v", ctxOut)
		}
	})
}
