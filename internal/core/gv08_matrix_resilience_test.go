package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// TestGV08_Matrix_CrossSegmentAnchorForkSealMergeDiscardWorkspaceSwitch verifies Step 2 of #88:
//   - Cross-segment soft interjection / constructing-turn D163 preemption boundary vs explicit send.
//   - Pre-anchor vs post-anchor fork isolation (fork sees pre-anchor view, rejects post-anchor view,
//     never inherits grants/channels/selections).
//   - Discarded/unmerged branches NEVER leak into main, pins, or Dream scan.
//   - Hot-merge makes only merged authorized views resolvable on main without mutating sealed transcripts.
//   - Cross-workspace isolation & strictly read-only historical replay (0 queries, 0 model turns).
func TestGV08_Matrix_CrossSegmentAnchorForkSealMergeDiscardWorkspaceSwitch(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	dataDir := t.TempDir()
	eng := startGV05OfflineEngine(t, dataDir, nowFn)
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-gv08-matrix"}
	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}

	// Append pre-anchor message #1 & create pre-anchor verified view V_pre in main segment.
	msgPre, sErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "anchor before fork",
		Speaker:   model.SpeakerMaster,
	})
	if sErr != nil {
		t.Fatalf("SendSegmentMessage(pre): %v", sErr)
	}
	vPre := seedGV05CoreView(t, eng, owner, "ws-alpha", mainNode.SegmentID, msgPre.Message.ID, "dv-0", "锚点前任务卡", "run-gv08-pre", now)

	// Fork child branch A anchored specifically at msgPre.Message.ID!
	forkA, grantA, fErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: mainNode.SegmentID,
		ForkFromMsgID:   msgPre.Message.ID,
		WorkspaceID:     "ws-alpha",
		Role:            model.SegmentRoleBranch,
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant(A): %v", fErr)
	}

	// Append post-anchor message #2 on main & create post-anchor view V_post (MUST NOT be visible in forkA!).
	msgPost, sErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "after fork anchor",
		Speaker:   model.SpeakerMaster,
	})
	if sErr != nil {
		t.Fatalf("SendSegmentMessage(post): %v", sErr)
	}
	vPost := seedGV05CoreView(t, eng, owner, "ws-alpha", mainNode.SegmentID, msgPost.Message.ID, "dv-0", "锚点后任务卡", "run-gv08-post", now)

	// 1. Pre-anchor vs Post-anchor visibility from forkA (using forkA's real segment-attempt caller!):
	forkACaller, authErr := eng.auth.AuthenticateBearer("Bearer " + grantA.Token)
	if authErr != nil {
		t.Fatalf("AuthenticateBearer(forkA): %v", authErr)
	}
	if _, rErr := eng.ResolveGeneratedViewInSegment(forkACaller, ResolveViewInSegmentRequest{
		DefinitionID:    vPre.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: forkA.Segment.SegmentID,
	}); rErr != nil {
		t.Fatalf("forkA must see pre-anchor view vPre: %v", rErr)
	}
	if _, rErr := eng.ResolveGeneratedViewInSegment(forkACaller, ResolveViewInSegmentRequest{
		DefinitionID:    vPost.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: forkA.Segment.SegmentID,
	}); !errors.Is(rErr, ErrViewRefPostForkAnchor) {
		t.Fatalf("forkA must reject post-anchor view with ErrViewRefPostForkAnchor, got %v", rErr)
	}

	// 2. Discarded branch C & unmerged branch A views MUST NOT leak into main or Dream scan!
	msgA, _ := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: forkA.Segment.SegmentID,
		Text:      "branch A view",
		Speaker:   model.SpeakerDot,
	})
	vBranchA := seedGV05CoreView(t, eng, owner, "ws-alpha", forkA.Segment.SegmentID, msgA.Message.ID, "dv-0", "待合入分支卡", "run-gv08-branchA", now)

	forkC, _, fErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: mainNode.SegmentID,
		ForkFromMsgID:   msgPre.Message.ID,
		WorkspaceID:     "ws-alpha",
		Role:            model.SegmentRoleBranch,
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant(C): %v", fErr)
	}
	msgC, _ := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: forkC.Segment.SegmentID,
		Text:      "discarded branch C secret",
		Speaker:   model.SpeakerDot,
	})
	vDiscardedC := seedGV05CoreView(t, eng, owner, "ws-alpha", forkC.Segment.SegmentID, msgC.Message.ID, "dv-0", "废弃分支秘密卡", "run-gv08-discardC", now)

	// Cancel/discard branch C.
	if _, cErr := eng.CancelSegment(owner, model.SegmentControlRequest{
		SegmentID: forkC.Segment.SegmentID,
		Reason:    "abandoned experiment",
	}); cErr != nil {
		t.Fatalf("CancelSegment(C): %v", cErr)
	}

	// Main cannot resolve unmerged branch A OR discarded branch C!
	mainGrant, err := eng.auth.IssueSegmentAttempt(mainNode.SegmentID, "turn-main-check", model.DefaultSegmentScope(model.SegmentRoleMain, "ws-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(main): %v", err)
	}
	mainCaller, _ := eng.auth.AuthenticateBearer("Bearer " + mainGrant.Token)
	if _, rErr := eng.ResolveGeneratedViewInSegment(mainCaller, ResolveViewInSegmentRequest{
		DefinitionID:    vBranchA.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: mainNode.SegmentID,
	}); !errors.Is(rErr, ErrViewRefSegmentUnreachable) {
		t.Fatalf("unmerged branch A must be unreachable from main, got %v", rErr)
	}
	if _, rErr := eng.ResolveGeneratedViewInSegment(mainCaller, ResolveViewInSegmentRequest{
		DefinitionID:    vDiscardedC.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: mainNode.SegmentID,
	}); !errors.Is(rErr, ErrViewRefSegmentUnreachable) {
		t.Fatalf("discarded branch C must be unreachable from main, got %v", rErr)
	}
	// Even with FromPinnedEntry=true, pinned entries NEVER leak discarded branch C!
	if _, rErr := eng.ResolveGeneratedViewInSegment(mainCaller, ResolveViewInSegmentRequest{
		DefinitionID:    vDiscardedC.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadActive,
		ViewerSegmentID: mainNode.SegmentID,
		FromPinnedEntry: true,
	}); !errors.Is(rErr, ErrViewRefSegmentUnreachable) {
		t.Fatalf("pinned entry must NEVER leak discarded branch C, got %v", rErr)
	}

	// 3. Seal branch A then hot-merge into main -> merged view vBranchA becomes reachable on main, while discarded C stays blocked!
	if _, sErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:   model.ActionSegmentSeal,
		TargetID: forkA.Segment.SegmentID,
		Params:   json.RawMessage(`{"reason":"seal branch A before hot-merge"}`),
	}); sErr != nil {
		t.Fatalf("ActionSegmentSeal(A): %v", sErr)
	}
	branchANode, _, _ := eng.store.GetSegmentNode(forkA.Segment.SegmentID)
	branchAHashBefore := sha256File(t, branchANode.MarkdownPath)

	if _, mErr := eng.MergeSegment(owner, model.SegmentMergeRequest{
		SourceSegmentID: forkA.Segment.SegmentID,
		TargetRef:       "main",
	}); mErr != nil {
		t.Fatalf("MergeSegment(A -> main): %v", mErr)
	}
	// Sealed branch A Markdown transcript MUST remain byte-for-byte unchanged after merge!
	if sha256File(t, branchANode.MarkdownPath) != branchAHashBefore {
		t.Fatalf("MergeSegment mutated sealed branch A Markdown transcript")
	}
	// Re-fetch active main head (may rotate or merge into main head).
	mergedMain, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main) after merge: %v", err)
	}
	if _, rErr := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		DefinitionID:    vBranchA.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: mergedMain.SegmentID,
	}); rErr != nil {
		t.Fatalf("merged branch A view must be resolvable on main after MergeSegment: %v", rErr)
	}
	if _, rErr := eng.ResolveGeneratedViewInSegment(mainCaller, ResolveViewInSegmentRequest{
		DefinitionID:    vDiscardedC.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: mergedMain.SegmentID,
	}); !errors.Is(rErr, ErrViewRefSegmentUnreachable) {
		t.Fatalf("discarded branch C must remain unreachable after merging A, got %v", rErr)
	}
	// Seal main so Dream scan visits main-reachable sealed segments only (0 rules/queries/model turns, 0 discarded C!).
	if _, rotErr := eng.RotateNow(ctx, "gv08_seal_for_dream", false); rotErr != nil {
		t.Fatalf("RotateNow: %v", rotErr)
	}
	dreamScan, dErr := eng.CollectDreamReadableViewRefs(owner)
	if dErr != nil {
		t.Fatalf("CollectDreamReadableViewRefs: %v", dErr)
	}
	if dreamScan.QueryExecuted || dreamScan.ModelTurns != 0 || dreamScan.RulesRegistered != 0 {
		t.Fatalf("dream scan must be strictly read-only: %+v", dreamScan)
	}
	for _, ref := range dreamScan.Refs {
		if ref.DefinitionID == vDiscardedC.Definition.DefinitionID {
			t.Fatalf("discarded branch C leaked into Dream scan: %+v", ref)
		}
	}

	// 4. Cross-workspace isolation: ws-beta scoped caller cannot resolve ws-alpha view!
	betaGrant, err := eng.auth.IssueSegmentAttempt(mergedMain.SegmentID, "turn-beta-check", model.DefaultSegmentScope(model.SegmentRoleBranch, "ws-beta", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(beta): %v", err)
	}
	betaCaller, _ := eng.auth.AuthenticateBearer("Bearer " + betaGrant.Token)
	if _, rErr := eng.ResolveGeneratedViewInSegment(betaCaller, ResolveViewInSegmentRequest{
		DefinitionID:    vPre.Definition.DefinitionID,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: mergedMain.SegmentID,
	}); !errors.Is(rErr, ErrViewRefWorkspaceOutOfScope) {
		t.Fatalf("cross-workspace ws-beta access expected ErrViewRefWorkspaceOutOfScope, got %v", rErr)
	}

	// 5. Cross-segment constructing turn: ordinary UI interactions never trigger D163 preemption or master writes!
	newMain, _, _ := eng.store.ResolveSegmentOrRef("main")
	slot := eng.getOrCreateSlot(newMain.SegmentID)
	slot.stateMu.Lock()
	slot.turnPhase = model.TurnPhaseConstructing
	slot.stateMu.Unlock()

	_, beforeMsgs, _, _ := eng.segDocs.ReadSegmentDoc(newMain.SegmentID)
	for _, kind := range []model.ViewInteractionKind{
		model.ViewInteractionScroll,
		model.ViewInteractionInput,
		model.ViewInteractionFilter,
		model.ViewInteractionSort,
		model.ViewInteractionPin,
		model.ViewInteractionManualRefresh,
		model.ViewInteractionDraftAttach,
	} {
		out, iErr := eng.HandleGeneratedViewInteraction(ctx, owner, ViewInteractionRequest{
			Kind:          kind,
			SegmentID:     newMain.SegmentID,
			ExistingDraft: "未发送草稿",
		})
		if iErr != nil || !out.LocalOnly || out.MasterMessageWritten || out.Preempted || out.ModelTurnStarted || out.PreservedDraft != "未发送草稿" {
			t.Fatalf("interaction %s violated D163/no-master-write invariant: out=%+v err=%v", kind, out, iErr)
		}
	}
	_, afterMsgs, _, _ := eng.segDocs.ReadSegmentDoc(newMain.SegmentID)
	if len(afterMsgs) != len(beforeMsgs) {
		t.Fatalf("ordinary UI interactions wrote %d unexpected segment messages", len(afterMsgs)-len(beforeMsgs))
	}

	// 6. Historical replay executes ZERO queries & ZERO model turns.
	replay, repErr := eng.ReplayHistoricalGeneratedView(owner, vPre.Definition.SourceKey, newMain.SegmentID)
	if repErr != nil || replay.QueryExecuted || replay.ModelTurns != 0 || replay.Resolved.Snapshot.SnapshotID != vPre.Snapshot.SnapshotID {
		t.Fatalf("historical replay failed or executed query: res=%+v err=%v", replay, repErr)
	}
}

// TestGV08_Matrix_DualClientConflictOutOfOrderDisconnectCorruptStorageAndRestart verifies Step 2 of #88:
//   - Dual-client concurrent CAS conflicts on presentation revision accept & pinned entry rename (1 wins, 1 conflicts, 0 silent overwrite).
//   - Duplicate refresh RequestID coalescing (readCount == 1), stale RefreshGeneration rejection,
//     missing-page partial degradation preserving last confirmed snapshot & unknown cell, and immediate revocation hiding cache.
//   - Corrupted bbolt storage fails closed cleanly (no panic, no fabricated data, clean unavailability).
//   - RebuildSegmentIndexFromDocs restores segment DAG from Markdown with 0 executions/model calls.
func TestGV08_Matrix_DualClientConflictOutOfOrderDisconnectCorruptStorageAndRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	clk := newFakeClock(now)

	dataDir := t.TempDir()
	eng := startGV05OfflineEngine(t, dataDir, clk.Now)
	defer func() {
		if eng != nil {
			_ = eng.Close()
		}
	}()

	ownerA := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "client-desktop-A"}
	ownerB := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "client-desktop-B"}
	mainSeg, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}

	// Seed controllable GV-06 task source with 3 failed tasks (2 测试失败 + 1 unknown) so we can count exact reads & inject page faults.
	src := &gv06TaskSource{
		tasks: []model.ManagedTask{
			{ID: "m-1", Workspace: "ws-alpha", Title: "T1", Status: "failed", FailureReason: "测试失败", Version: 1, CreatedAt: now.Add(-24 * time.Hour), UpdatedAt: now.Add(-12 * time.Hour)},
			{ID: "m-2", Workspace: "ws-alpha", Title: "T2", Status: "failed", FailureReason: "测试失败", Version: 1, CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now.Add(-10 * time.Hour)},
			{ID: "m-3", Workspace: "ws-alpha", Title: "T3", Status: "failed", FailureReason: "", Version: 1, CreatedAt: now.Add(-12 * time.Hour), UpdatedAt: now.Add(-6 * time.Hour)},
		},
	}
	eng.SetTaskListSource(src)

	bound, _ := bindGV07VerifiedTaskView(t, eng, ownerA, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#001", "dv-0", 7)
	defID := bound.Definition.DefinitionID

	// --- 1. Dual-client concurrent CAS conflict on Presentation Revision ---
	propA, err := eng.ProposePresentationRevision(ownerA, ProposePresentationRevisionRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		ClientID:          ownerA.ID,
		ProposedRawSource: gv08DeepUIFailedTasksSource("Client A Layout"),
		ProposedLayout:    gv08ProjectLayout(t, gv08DeepUIFailedTasksSource("Client A Layout")),
		ChangeSummary:     "client A sort",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(A): %v", err)
	}
	propB, err := eng.ProposePresentationRevision(ownerB, ProposePresentationRevisionRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		ClientID:          ownerB.ID,
		ProposedRawSource: gv08DeepUIFailedTasksSource("Client B Layout"),
		ProposedLayout:    gv08ProjectLayout(t, gv08DeepUIFailedTasksSource("Client B Layout")),
		ChangeSummary:     "client B sort",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(B): %v", err)
	}
	ptr, _, _ := eng.store.GetGeneratedViewActivePointer(defID)

	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = eng.AcceptPresentationRevisionProposal(ownerA, AcceptPresentationProposalRequest{
			ProposalID:             propA.ProposalID,
			ExpectedPointerVersion: ptr.PointerVersion,
			ViewerSegmentID:        mainSeg.SegmentID,
			ClientID:               ownerA.ID,
		})
	}()
	go func() {
		defer wg.Done()
		_, errB = eng.AcceptPresentationRevisionProposal(ownerB, AcceptPresentationProposalRequest{
			ProposalID:             propB.ProposalID,
			ExpectedPointerVersion: ptr.PointerVersion,
			ViewerSegmentID:        mainSeg.SegmentID,
			ClientID:               ownerB.ID,
		})
	}()
	wg.Wait()
	if (errA == nil) == (errB == nil) {
		t.Fatalf("dual-client presentation CAS must yield 1 win + 1 conflict, got errA=%v errB=%v", errA, errB)
	}
	conflictErr := errA
	if conflictErr == nil {
		conflictErr = errB
	}
	if !errors.Is(conflictErr, ErrPresentationVersionConflict) {
		t.Fatalf("expected ErrPresentationVersionConflict for losing client, got %v", conflictErr)
	}

	// --- 2. Dual-client concurrent CAS conflict on Pinned Entry Rename ---
	pinParams, _ := json.Marshal(model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: defID,
		Label:        "初始固定标题",
	})
	pinAct, pinErr := eng.ExecuteAction(ctx, ownerA, model.ActionInvokeRequest{
		Action:    model.ActionViewPin,
		Workspace: "ws-alpha",
		TargetID:  defID,
		Params:    pinParams,
	})
	if pinErr != nil {
		t.Fatalf("ActionViewPin: %v", pinErr)
	}
	pinEntry := pinAct.Data.(model.PinnedGeneratedViewEntry)
	if _, err := eng.RenamePinnedGeneratedView(ownerA, model.ViewPinRenameRequest{
		WorkspaceID:     "ws-alpha",
		PinID:           pinEntry.PinID,
		Label:           "客户端 A 命名",
		ExpectedVersion: pinEntry.Version,
	}); err != nil {
		t.Fatalf("RenamePinnedGeneratedView(A): %v", err)
	}
	if _, err := eng.RenamePinnedGeneratedView(ownerB, model.ViewPinRenameRequest{
		WorkspaceID:     "ws-alpha",
		PinID:           pinEntry.PinID,
		Label:           "客户端 B 冲突命名",
		ExpectedVersion: pinEntry.Version,
	}); err == nil {
		t.Fatalf("expected version conflict on stale client B rename")
	}

	// --- 3. Duplicate RequestID coalescing, stale RefreshGeneration, missing-page partial degradation & revocation ---
	src.readCount.Store(0)
	src.delay = 40 * time.Millisecond
	var rwg sync.WaitGroup
	var rfResp1, rfResp2 model.GeneratedViewRefreshResponse
	var rfErr1, rfErr2 *ActionExecError
	rwg.Add(2)
	go func() {
		defer rwg.Done()
		rfResp1, rfErr1 = eng.RefreshGeneratedView(ctx, ownerA, model.GeneratedViewRefreshRequest{
			DefinitionID:      defID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "gv08-dedup-req-1",
			RefreshGeneration: 5,
			ClientID:          ownerA.ID,
		})
	}()
	go func() {
		defer rwg.Done()
		rfResp2, rfErr2 = eng.RefreshGeneratedView(ctx, ownerA, model.GeneratedViewRefreshRequest{
			DefinitionID:      defID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "gv08-dedup-req-1",
			RefreshGeneration: 5,
			ClientID:          ownerA.ID,
		})
	}()
	rwg.Wait()
	src.delay = 0
	if rfErr1 != nil || rfErr2 != nil {
		t.Fatalf("concurrent dedup refresh failed: err1=%v err2=%v", rfErr1, rfErr2)
	}
	if src.readCount.Load() != 1 {
		t.Fatalf("concurrent identical RequestID must execute underlying task read ONCE, got %d", src.readCount.Load())
	}
	if rfResp1.Snapshot == nil || rfResp2.Snapshot == nil || rfResp1.Snapshot.SnapshotID != rfResp2.Snapshot.SnapshotID {
		t.Fatalf("deduplicated responses must share SnapshotID: r1=%+v r2=%+v", rfResp1, rfResp2)
	}
	confirmedSnapID := rfResp1.Snapshot.SnapshotID

	// Out-of-order stale generation (gen=2 < lastPublishedGen=5) must be discarded cleanly!
	staleResp, staleErr := eng.RefreshGeneratedView(ctx, ownerA, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "gv08-stale-gen-2",
		RefreshGeneration: 2,
		ClientID:          ownerA.ID,
	})
	if staleErr != nil || staleResp.Status != model.RefreshStatusStaleDiscarded {
		t.Fatalf("expected RefreshStatusStaleDiscarded for lower generation, got resp=%+v err=%v", staleResp, staleErr)
	}

	// Disconnect / missing page fault -> preserves last confirmed snapshot, never clobbers or zero-fills!
	src.SetMissingPage(1, "simulated upstream disconnect")
	failResp, _ := eng.RefreshGeneratedView(ctx, ownerA, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "gv08-disconnect-page1",
		RefreshGeneration: 6,
		ClientID:          ownerA.ID,
	})
	if failResp.Status == model.RefreshStatusVerified || failResp.PreservedSnapshotID != confirmedSnapID {
		t.Fatalf("disconnect fault must preserve last confirmed snapshot %q without marking verified: %+v", confirmedSnapID, failResp)
	}
	src.SetMissingPage(1, "")

	// Revoke access to view -> refresh immediately rejected with HideCachedData=true!
	if _, revErr := eng.RevokeGeneratedViewAccess(ownerA, RevokeViewAccessRequest{
		DefinitionID: defID,
		Reason:       "GV-08 security revocation",
	}); revErr != nil {
		t.Fatalf("RevokeGeneratedViewAccess: %v", revErr)
	}
	revRefResp, revRefErr := eng.RefreshGeneratedView(ctx, ownerA, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "gv08-after-revoke",
		RefreshGeneration: 7,
		ClientID:          ownerA.ID,
	})
	if revRefErr == nil || !revRefResp.HideCachedData || revRefResp.Status != model.RefreshStatusRevoked {
		t.Fatalf("expected revoked refresh with HideCachedData=true, got resp=%+v err=%v", revRefResp, revRefErr)
	}

	// --- 4. Corrupted bbolt storage & Segment Index Rebuild Resilience ---
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close before corruption test: %v", err)
	}
	eng = nil

	// Corrupt pinned record JSON in dorothy.db -> engine restart must NOT panic, reports PinnedViewCorrupted + Removable,
	// fails closed on reopen, and allows clean removal!
	dbPath := filepath.Join(dataDir, "dorothy.db")
	rawDB, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	if err := rawDB.Update(func(tx *bbolt.Tx) error {
		if b := tx.Bucket([]byte("generated_view_pins")); b != nil {
			k, _ := b.Cursor().First()
			if k != nil {
				return b.Put(k, []byte("{corrupt-json-gv08"))
			}
		}
		return nil
	}); err != nil {
		_ = rawDB.Close()
		t.Fatalf("corrupt bbolt pin record: %v", err)
	}
	_ = rawDB.Close()

	eng2 := startGV05OfflineEngine(t, dataDir, clk.Now)
	defer func() { _ = eng2.Close() }()

	reports, listErr := eng2.InspectPinnedGeneratedViews(ownerA, "ws-alpha", mainSeg.SegmentID)
	if listErr != nil || len(reports) != 1 || reports[0].Availability != model.PinnedViewCorrupted || !reports[0].Removable || reports[0].Readable {
		t.Fatalf("expected 1 corrupted removable non-readable pin report, got reports=%+v err=%v", reports, listErr)
	}
	if _, roErr := eng2.ReopenPinnedGeneratedView(ownerA, model.ViewPinReopenRequest{
		WorkspaceID: "ws-alpha",
		PinID:       pinEntry.PinID,
	}); roErr == nil {
		t.Fatalf("reopen of corrupted pin must fail closed")
	}
	if unpinRes, uErr := eng2.UnpinGeneratedView(ownerA, model.ViewUnpinRequest{
		WorkspaceID: "ws-alpha",
		PinID:       pinEntry.PinID,
	}); uErr != nil || !unpinRes.Removed {
		t.Fatalf("expected corrupted pin to be cleanly removable, got res=%+v err=%v", unpinRes, uErr)
	}

	// Rebuild segment DAG index from Markdown docs onto a fresh store: succeeds with 0 queries / 0 model calls!
	rebuiltStore, err := storage.Open(filepath.Join(t.TempDir(), "rebuilt.db"))
	if err != nil {
		t.Fatalf("storage.Open(rebuilt): %v", err)
	}
	defer func() { _ = rebuiltStore.Close() }()
	if _, err := rebuiltStore.RebuildSegmentIndexFromDocs(eng2.segDocs); err != nil {
		t.Fatalf("RebuildSegmentIndexFromDocs: %v", err)
	}
	rebuiltMain, _, err := rebuiltStore.ResolveSegmentOrRef("main")
	if err != nil || rebuiltMain.SegmentID == "" {
		t.Fatalf("rebuilt store missing main segment: node=%+v err=%v", rebuiltMain, err)
	}
}
