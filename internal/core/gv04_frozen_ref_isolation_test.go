package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/deepui"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func startGV04TestEngine(t *testing.T, dataDir string, nowFn func() time.Time) (*Engine, *fakeACPFactory) {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	acpFac := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   acpFac.New,
		Browser:        &fakeBrowser{},
		Now:            nowFn,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	if nowFn != nil {
		eng.store.SetNowFunc(nowFn)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, acpFac
}

func seedGV04VerifiedTaskRun(
	t *testing.T,
	st *storage.Store,
	runID, wsID, segID, callerID, turnID string,
	rows []any,
	now time.Time,
) {
	t.Helper()
	rec := model.TemporaryReflexRunRecord{
		Key:         "reflex:" + runID,
		CallerScope: callerID,
		RequestID:   "req-" + runID,
		PayloadHash: "hash-" + runID,
		Result: model.TemporaryReflexResult{
			RunID:      runID,
			Mode:       model.ReflexModeSingle,
			Persistent: false,
			Scheduled:  false,
			Status:     model.ReflexRunSucceeded,
			Source:     callerID,
			CallerKind: model.CallerOwnerClient,
			SegmentID:  segID,
			AttemptID:  turnID,
			Steps: []model.ReflexStepReceipt{
				{
					ID:       "step-list-failed",
					Index:    0,
					Kind:     model.ReflexStepKindAction,
					Op:       model.ActionTaskList,
					Status:   model.ReflexStepSucceeded,
					Mutating: false,
					Coverage: &model.ReflexCoverage{
						ScannedRecords: len(rows) + 1,
						MatchedRecords: len(rows),
						TotalKnown:     len(rows) + 1,
						Complete:       true,
						PagesRead:      1,
					},
					Data: map[string]any{
						"workspace_id":     wsID,
						"available_fields": []any{"id", "failure_reason", "last_failed_at", "attempt_no"},
						"items":            rows,
					},
				},
			},
			StartedAt:  now,
			FinishedAt: now,
		},
	}
	if _, err := st.SaveReflexRun(rec); err != nil {
		t.Fatalf("SaveReflexRun(%s): %v", runID, err)
	}
}

func buildGV04TaskTableLayout(title string, cols []string, maxLimit float64, includeNotes bool) model.NormalizedViewLayout {
	tableCols := make([]model.ProjectedTableColumn, 0, len(cols))
	mappings := make([]model.FieldMapping, 0, len(cols))
	for _, col := range cols {
		tableCols = append(tableCols, model.ProjectedTableColumn{
			Key:        col,
			Label:      col,
			Filterable: true,
			Sortable:   true,
		})
		mappings = append(mappings, model.FieldMapping{
			SlotID:      "col:" + col,
			ColumnKey:   col,
			SourceField: col,
			Label:       col,
		})
	}
	minVal := 1.0
	maxVal := maxLimit
	controls := []model.ControlDescriptor{
		{
			ControlID:    "reason_filter",
			Stable:       true,
			NodeType:     model.ProjectedNodeChoice,
			Label:        "Failure Reason",
			ValueKind:    model.ControlValueString,
			DefaultValue: model.ProjectedString("all"),
			Constraint: model.ControlConstraint{
				AllowedValues: []string{"all", "test_failure", "unknown"},
				SemanticKey:   "failure_reason_filter",
			},
		},
		{
			ControlID:    "max_rows",
			Stable:       true,
			NodeType:     model.ProjectedNodeSlider,
			Label:        "Max Rows",
			ValueKind:    model.ControlValueNumber,
			DefaultValue: model.ProjectedNumber(10, "10"),
			Constraint: model.ControlConstraint{
				Min:         &minVal,
				Max:         &maxVal,
				SemanticKey: "row_limit",
			},
		},
	}
	if includeNotes {
		controls = append(controls, model.ControlDescriptor{
			ControlID:    "reviewer_note",
			Stable:       true,
			NodeType:     model.ProjectedNodeInput,
			Label:        "Reviewer Note",
			ValueKind:    model.ControlValueString,
			DefaultValue: model.ProjectedString(""),
			Constraint:   model.ControlConstraint{MaxLength: 200, SemanticKey: "note"},
		})
	}
	return model.NormalizedViewLayout{
		SchemaVersion:   model.GeneratedViewSchemaVersion,
		Title:           title,
		Controls:        controls,
		FieldMappings:   mappings,
		RedactedSummary: title + " (columns: " + strings.Join(cols, ", ") + ")",
		Root: &model.ProjectedNode{
			NodeID:   "root",
			StableID: true,
			Type:     model.ProjectedNodeStack,
			Children: []model.ProjectedNode{
				{
					NodeID:     "failed_tasks_table",
					StableID:   true,
					Type:       model.ProjectedNodeTable,
					Label:      title,
					Sortable:   true,
					Filterable: true,
					Columns:    tableCols,
				},
			},
		},
		Stats: model.LayoutStats{NodeCount: 2, TableCount: 1, MaxTableCols: len(cols)},
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// TestGV04_1_FreezeTaskAAttempt3SwitchToBNoDriftAndExplicitSendOnly verifies GV-04-1 & §5:
//   - Ordinary UI interactions (scroll, input, filter, sort, pin, manual refresh, draft attach,
//     background receipt, reminder, dream) never attach frozen dialogue refs, never write master
//     messages, never trigger D163 preemption, and preserve existing drafts.
//   - Freezing Task A attempt 3 at explicit send time and then switching UI/workspace to Card B
//     (and advancing Card A's active pointer) keeps both frozen resolution and subsequent
//     presentation proposals strictly bound to Card A, Task A attempt 3, rev 1, snap 1.
func TestGV04_1_FreezeTaskAAttempt3SwitchToBNoDriftAndExplicitSendOnly(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-client-1"}

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}
	// Append initial messages in main segment so view source keys use real segment msg IDs.
	msgA, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "Show failed tasks in ws-alpha",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(A): %v", execErr)
	}
	msgB, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "Show failed tasks in ws-beta",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(B): %v", execErr)
	}

	seedGV04VerifiedTaskRun(t, eng.store, "run-alpha-1", "ws-alpha", mainNode.SegmentID, owner.ID, "turn-a", []any{
		map[string]any{"id": "task-A", "failure_reason": "test_failure", "last_failed_at": "2026-12-20T08:00:00Z", "attempt_no": 3, "version": 7},
		map[string]any{"id": "task-A2", "failure_reason": "unknown", "last_failed_at": "2026-12-19T08:00:00Z", "attempt_no": 1, "version": 2},
	}, baseTime)
	seedGV04VerifiedTaskRun(t, eng.store, "run-beta-1", "ws-beta", mainNode.SegmentID, owner.ID, "turn-b", []any{
		map[string]any{"id": "task-B", "failure_reason": "build_error", "last_failed_at": "2026-12-20T08:30:00Z", "attempt_no": 1, "version": 4},
	}, baseTime)

	srcA := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   mainNode.SegmentID,
		MessageID:   msgA.Message.ID,
		BlockID:     "dv-0",
	}
	viewA, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcA,
		RawSource: "title = \"Alpha Failed Tasks\"\nroot = Table()",
		Layout:    buildGV04TaskTableLayout("Alpha Failed Tasks", []string{"id", "failure_reason", "last_failed_at"}, 20, true),
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-alpha-1",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id", "failure_reason", "last_failed_at", "attempt_no"},
			WorkspaceID:       "ws-alpha",
			SegmentID:         mainNode.SegmentID,
			TurnID:            "turn-a",
			BlockID:           "dv-0",
			CallerKind:        owner.Kind,
			CallerID:          owner.ID,
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(A): %v", err)
	}
	if !viewA.Snapshot.IsVerified() {
		t.Fatalf("expected verified snapshot for View A, got trust=%s status=%s reason=%s", viewA.Snapshot.TrustLevel, viewA.Snapshot.Status, viewA.Snapshot.DegradeReason)
	}

	srcB := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-beta",
		SegmentID:   mainNode.SegmentID,
		MessageID:   msgB.Message.ID,
		BlockID:     "dv-0",
	}
	viewB, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcB,
		RawSource: "title = \"Beta Failed Tasks\"\nroot = Table()",
		Layout:    buildGV04TaskTableLayout("Beta Failed Tasks", []string{"id", "failure_reason", "last_failed_at"}, 20, false),
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-beta-1",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id", "failure_reason", "last_failed_at", "attempt_no"},
			WorkspaceID:       "ws-beta",
			SegmentID:         mainNode.SegmentID,
			TurnID:            "turn-b",
			BlockID:           "dv-0",
			CallerKind:        owner.Kind,
			CallerID:          owner.ID,
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(B): %v", err)
	}

	// Simulate main foreground segment currently constructing so any human send would preempt (D163),
	// proving ordinary UI interactions NEVER trigger D163 preemption or master writes!
	mainSlot := eng.getOrCreateSlot(mainNode.SegmentID)
	mainSlot.stateMu.Lock()
	mainSlot.turnPhase = model.TurnPhaseConstructing
	mainSlot.stateMu.Unlock()

	_, beforeMsgs, _, err := eng.segDocs.ReadSegmentDoc(mainNode.SegmentID)
	if err != nil {
		t.Fatalf("ReadSegmentDoc: %v", err)
	}

	ordinaryKinds := []model.ViewInteractionKind{
		model.ViewInteractionScroll,
		model.ViewInteractionInput,
		model.ViewInteractionFilter,
		model.ViewInteractionSort,
		model.ViewInteractionPin,
		model.ViewInteractionManualRefresh,
		model.ViewInteractionDraftAttach,
		model.ViewInteractionBackgroundReceipt,
		model.ViewInteractionReminder,
		model.ViewInteractionDream,
	}
	for _, kind := range ordinaryKinds {
		outcome, iErr := eng.HandleGeneratedViewInteraction(context.Background(), owner, ViewInteractionRequest{
			Kind:          kind,
			SegmentID:     mainNode.SegmentID,
			ExistingDraft: "master's unsent draft text",
			FreezeTarget: &FreezeGeneratedViewRefRequest{
				RequestID:        "should-not-freeze-" + string(kind),
				TriggerKind:      kind,
				WorkspaceID:      "ws-alpha",
				RequestSegmentID: mainNode.SegmentID,
				DefinitionID:     viewA.Definition.DefinitionID,
			},
		})
		if iErr != nil {
			t.Fatalf("HandleGeneratedViewInteraction(%s): %v", kind, iErr)
		}
		if !outcome.LocalOnly || outcome.MasterMessageWritten || outcome.Preempted || outcome.ModelTurnStarted || outcome.FrozenRef != nil {
			t.Fatalf("ordinary interaction %s leaked side effects: %+v", kind, outcome)
		}
		if outcome.PreservedDraft != "master's unsent draft text" {
			t.Fatalf("ordinary interaction %s clobbered draft: %q", kind, outcome.PreservedDraft)
		}
		if _, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
			RequestID:        "direct-non-explicit-" + string(kind),
			TriggerKind:      kind,
			WorkspaceID:      "ws-alpha",
			RequestSegmentID: mainNode.SegmentID,
			DefinitionID:     viewA.Definition.DefinitionID,
		}); !errors.Is(err, ErrViewRefNotExplicitSend) {
			t.Fatalf("FreezeTargetForRequest(%s) expected ErrViewRefNotExplicitSend, got %v", kind, err)
		}
	}

	// Verify main head did NOT preempt and segment message count did NOT change during ordinary interactions.
	curMain, _, _ := eng.store.ResolveSegmentOrRef("main")
	if curMain.SegmentID != mainNode.SegmentID {
		t.Fatalf("ordinary interactions must not preempt main head: got %s want %s", curMain.SegmentID, mainNode.SegmentID)
	}
	_, afterOrdinaryMsgs, _, _ := eng.segDocs.ReadSegmentDoc(mainNode.SegmentID)
	if len(afterOrdinaryMsgs) != len(beforeMsgs) {
		t.Fatalf("ordinary interactions wrote messages: before=%d after=%d", len(beforeMsgs), len(afterOrdinaryMsgs))
	}

	// Reset turnPhase to idle before explicit send freeze test.
	mainSlot.stateMu.Lock()
	mainSlot.turnPhase = model.TurnPhaseIdle
	mainSlot.stateMu.Unlock()

	// Explicit send: master selects Task A attempt 3 and says "Explain this and sort here by time".
	sendOutcome, err := eng.HandleGeneratedViewInteraction(context.Background(), owner, ViewInteractionRequest{
		Kind:      model.ViewInteractionExplicitSend,
		SegmentID: mainNode.SegmentID,
		Text:      "Explain Task A attempt 3 and sort here by last_failed_at",
		FreezeTarget: &FreezeGeneratedViewRefRequest{
			RequestID:        "req-explain-task-a-att3",
			ClientID:         "client-desktop-1",
			ViewInstanceID:   "view-inst-A",
			ViewGeneration:   3,
			TriggerKind:      model.ViewInteractionExplicitSend,
			WorkspaceID:      "ws-alpha",
			RequestSegmentID: mainNode.SegmentID,
			DefinitionID:     viewA.Definition.DefinitionID,
			ObjectRef: &model.GeneratedViewObjectRef{
				ObjectKind:    "task",
				ObjectID:      "task-A",
				WorkspaceID:   "ws-alpha",
				ObjectVersion: 7,
				AttemptID:     "att-3",
				AttemptNo:     3,
				Field:         "failure_reason",
			},
			SelectionAnchor: "row:task-A#attempt-3",
		},
	})
	if err != nil {
		t.Fatalf("HandleGeneratedViewInteraction(explicit_send): %v", err)
	}
	if sendOutcome.FrozenRef == nil || !sendOutcome.MasterMessageWritten {
		t.Fatalf("explicit send must freeze ref and write master message: %+v", sendOutcome)
	}
	frozenA := *sendOutcome.FrozenRef

	// Now simulate:
	// 1. User switches active UI/workspace to Card B (ws-beta),
	// 2. Card A also receives a newer presentation rev 2 and newer snapshot 2.
	newLayoutA := buildGV04TaskTableLayout("Alpha Failed Tasks v2", []string{"last_failed_at", "id", "failure_reason"}, 20, true)
	rev2A, _, err := eng.store.AppendPresentationRevision(storage.AppendPresentationRevisionRequest{
		DefinitionID:  viewA.Definition.DefinitionID,
		RawSource:     "title = \"Alpha Failed Tasks v2\"\nroot = Table()",
		Layout:        newLayoutA,
		ChangeSummary: "reordered later",
		CreatedBy:     "other-session",
	})
	if err != nil {
		t.Fatalf("AppendPresentationRevision: %v", err)
	}
	snap2A, _, err := eng.store.AppendResultSnapshot(storage.AppendResultSnapshotRequest{
		DefinitionID:              viewA.Definition.DefinitionID,
		CompatiblePresentationRev: rev2A.Revision,
		StaticMetrics:             map[string]model.ProjectedValue{"count": model.ProjectedNumber(99, "99")},
	})
	if err != nil {
		t.Fatalf("AppendResultSnapshot: %v", err)
	}
	if snap2A.SnapshotID == viewA.Snapshot.SnapshotID {
		t.Fatalf("expected distinct snapshot ID")
	}

	// Resolve frozen ref by RequestID: MUST stay pinned to Card A, Task A attempt 3, rev 1, snap 1 (zero drift!).
	resolvedRef, err := eng.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RequestID:        "req-explain-task-a-att3",
		NeedSnapshotData: true,
	})
	if err != nil {
		t.Fatalf("ResolveFrozenViewRef: %v", err)
	}
	if resolvedRef.Ref.DefinitionID != viewA.Definition.DefinitionID ||
		resolvedRef.Ref.WorkspaceID != "ws-alpha" ||
		resolvedRef.Presentation.Revision != 1 ||
		resolvedRef.Snapshot.SnapshotID != viewA.Snapshot.SnapshotID ||
		resolvedRef.Ref.ObjectRef == nil ||
		resolvedRef.Ref.ObjectRef.ObjectID != "task-A" ||
		resolvedRef.Ref.ObjectRef.AttemptNo != 3 ||
		resolvedRef.Ref.ObjectRef.AttemptID != "att-3" ||
		resolvedRef.Ref.ObjectRef.ObjectVersion != 7 ||
		resolvedRef.Ref.ObjectRef.Field != "failure_reason" {
		t.Fatalf("frozen ref drifted after switch to B and active updates: %+v", resolvedRef)
	}
	if resolvedRef.QueryExecuted || resolvedRef.ModelTurns != 0 || !resolvedRef.OfflineReadable {
		t.Fatalf("frozen ref resolution must be offline with 0 queries/turns: %+v", resolvedRef)
	}
	if len(resolvedRef.ProjectedMatches) != 1 || resolvedRef.ProjectedMatches[0]["id"].Str != "task-A" || resolvedRef.ProjectedMatches[0]["failure_reason"].Str != "test_failure" {
		t.Fatalf("expected snapshot projection strictly for task-A failure_reason, got %+v", resolvedRef.ProjectedMatches)
	}

	// Subsequent presentation proposal citing FrozenRefID (after user switched to Card B) MUST stay bound to Card A!
	propForA, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		FrozenRefID:    frozenA.RefID,
		ClientID:       "client-desktop-1",
		ProposedLayout: buildGV04TaskTableLayout("Alpha Sorted By Time", []string{"last_failed_at", "id", "failure_reason"}, 20, true),
		ChangeSummary:  "sort by last_failed_at",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(via FrozenRefID): %v", err)
	}
	if propForA.DefinitionID != viewA.Definition.DefinitionID || !propForA.SourceKey.Equal(srcA) {
		t.Fatalf("proposal drifted away from frozen Card A: def=%s src=%+v", propForA.DefinitionID, propForA.SourceKey)
	}

	// Attempting to pass Card B's DefinitionID alongside Card A's FrozenRefID MUST fail closed!
	if _, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		FrozenRefID:    frozenA.RefID,
		DefinitionID:   viewB.Definition.DefinitionID,
		ProposedLayout: buildGV04TaskTableLayout("Hijack B", []string{"id"}, 20, false),
	}); !errors.Is(err, ErrPresentationNotAllowed) {
		t.Fatalf("expected ErrPresentationNotAllowed on cross-card proposal hijack, got %v", err)
	}

	// Attempting to freeze an unobserved object or unapproved field against verified snapshot A MUST fail closed!
	if _, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-forged-object",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-alpha",
		RequestSegmentID: mainNode.SegmentID,
		DefinitionID:     viewA.Definition.DefinitionID,
		SnapshotID:       viewA.Snapshot.SnapshotID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-B-from-other-ws", WorkspaceID: "ws-alpha"},
	}); !errors.Is(err, ErrViewRefInvalid) {
		t.Fatalf("expected ErrViewRefInvalid for unobserved object on verified snapshot, got %v", err)
	}
	if _, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-unapproved-field",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-alpha",
		RequestSegmentID: mainNode.SegmentID,
		DefinitionID:     viewA.Definition.DefinitionID,
		SnapshotID:       viewA.Snapshot.SnapshotID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-A", WorkspaceID: "ws-alpha", Field: "unapproved_secret_col"},
	}); !errors.Is(err, ErrViewRefInvalid) {
		t.Fatalf("expected ErrViewRefInvalid for unapproved field on verified snapshot, got %v", err)
	}

	// Failed explicit send (e.g. stale ExpectedSegVer) MUST roll back the frozen ref cleanly so RequestID isn't orphaned!
	staleSegVer := int64(999)
	if _, err := eng.HandleGeneratedViewInteraction(context.Background(), owner, ViewInteractionRequest{
		Kind:           model.ViewInteractionExplicitSend,
		SegmentID:      mainNode.SegmentID,
		Text:           "Send that fails version check",
		ExpectedSegVer: &staleSegVer,
		FreezeTarget: &FreezeGeneratedViewRefRequest{
			RequestID:        "req-failed-send-rollback",
			TriggerKind:      model.ViewInteractionExplicitSend,
			WorkspaceID:      "ws-alpha",
			RequestSegmentID: mainNode.SegmentID,
			DefinitionID:     viewA.Definition.DefinitionID,
		},
	}); err == nil {
		t.Fatalf("expected error on stale segment version send")
	}
	if _, found, err := eng.store.GetFrozenGeneratedViewRefByRequest("req-failed-send-rollback"); err != nil || found {
		t.Fatalf("failed send must roll back frozen ref: found=%v err=%v", found, err)
	}
}

// TestGV04_1_PresentationRevisionDiffRebindGuardConcurrentCASAndRollback verifies GV-04 Step 2 & GV-04-1:
//   - Local sort/filter is preferred when columns already support it.
//   - Diff preview detects column reordering, control incompatibilities, and lost user inputs.
//   - Query target or unapproved field changes fail closed with ErrPresentationRebindRequired.
//   - Two clients concurrently accepting proposals for the same PointerVersion: strictly ONE succeeds,
//     the second fails with ErrPresentationVersionConflict and preserves master's draft.
//   - Rollback switches ActivePresentationRev only; factual snapshots & historical bindings never change.
func TestGV04_1_PresentationRevisionDiffRebindGuardConcurrentCASAndRollback(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-cas"}

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}
	msg, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "Create failed tasks view",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage: %v", execErr)
	}

	seedGV04VerifiedTaskRun(t, eng.store, "run-cas-1", "ws-cas", mainNode.SegmentID, owner.ID, "turn-1", []any{
		map[string]any{"id": "task-1", "failure_reason": "test_failure", "last_failed_at": "2026-12-20T09:00:00Z", "attempt_no": 2},
	}, baseTime)

	src := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-cas",
		SegmentID:   mainNode.SegmentID,
		MessageID:   msg.Message.ID,
		BlockID:     "dv-0",
	}
	created, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: src,
		RawSource: "title = \"Failed Tasks v1\"\nroot = Table()",
		Layout:    buildGV04TaskTableLayout("Failed Tasks v1", []string{"id", "failure_reason", "last_failed_at"}, 50, true),
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-cas-1",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id", "failure_reason", "last_failed_at"},
			WorkspaceID:       "ws-cas",
			SegmentID:         mainNode.SegmentID,
			TurnID:            "turn-1",
			BlockID:           "dv-0",
			CallerKind:        owner.Kind,
			CallerID:          owner.ID,
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment: %v", err)
	}
	defID := created.Definition.DefinitionID

	// 1. Local sort/filter should be preferred on existing sortable/filterable columns.
	if !ShouldPreferLocalPresentationOp(created.Definition, "sort", "last_failed_at") {
		t.Fatalf("expected ShouldPreferLocalPresentationOp=true for sortable column last_failed_at")
	}
	if ShouldPreferLocalPresentationOp(created.Definition, "sort", "nonexistent_col") {
		t.Fatalf("expected ShouldPreferLocalPresentationOp=false for unknown column")
	}

	// 2. Rebind guard: unapproved field in FieldMappings, raw table columns without FieldMappings, or shifted query target MUST fail closed!
	unapprovedLayout := buildGV04TaskTableLayout("Leaked Secret Field", []string{"id", "secret_token_field"}, 50, true)
	rebindProp, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:   defID,
		ProposedLayout: unapprovedLayout,
		ChangeSummary:  "add unapproved field",
	})
	if !errors.Is(err, ErrPresentationRebindRequired) || !rebindProp.Diff.RequiresRebind {
		t.Fatalf("expected ErrPresentationRebindRequired for unapproved field, got err=%v diff=%+v", err, rebindProp.Diff)
	}
	unapprovedColOnly := buildGV04TaskTableLayout("Leaked Table Column Only", []string{"id", "secret_col_only"}, 50, false)
	unapprovedColOnly.FieldMappings = nil
	if colOnlyProp, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:   defID,
		ProposedLayout: unapprovedColOnly,
	}); !errors.Is(err, ErrPresentationRebindRequired) || !colOnlyProp.Diff.RequiresRebind {
		t.Fatalf("expected ErrPresentationRebindRequired for unapproved table column without FieldMappings, got err=%v diff=%+v", err, colOnlyProp.Diff)
	}

	wsChangedProp, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:   defID,
		ProposedLayout: buildGV04TaskTableLayout("Reordered", []string{"last_failed_at", "id", "failure_reason"}, 50, true),
		ProposedQueryTarget: &model.PresentationQueryTarget{
			WorkspaceID: "ws-other",
			ActionName:  model.ActionTaskList,
		},
	})
	if !errors.Is(err, ErrPresentationRebindRequired) || !wsChangedProp.Diff.RequiresRebind {
		t.Fatalf("expected ErrPresentationRebindRequired for workspace target change, got err=%v diff=%+v", err, wsChangedProp.Diff)
	}

	// 3. Diff preview detects column reordering + lost user inputs (removed control & out-of-range slider).
	userLocalVals := map[string]model.ProjectedValue{
		"reason_filter": model.ProjectedString("test_failure"),
		"max_rows":      model.ProjectedNumber(30, "30"),           // will exceed new max=10!
		"reviewer_note": model.ProjectedString("check flaky test"), // control removed!
	}
	propClient1, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:       defID,
		ClientID:           "client-1",
		ProposedRawSource:  "title = \"Client 1 Layout\"",
		ProposedLayout:     buildGV04TaskTableLayout("Client 1 Layout", []string{"last_failed_at", "id", "failure_reason"}, 10, false),
		ChangeSummary:      "client-1 reorder & tighten limit",
		CurrentLocalValues: userLocalVals,
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(client-1): %v", err)
	}
	if !propClient1.Diff.ColumnsReordered {
		t.Fatalf("expected ColumnsReordered=true, got %+v", propClient1.Diff)
	}
	if !slices.Contains(propClient1.Diff.PreservedControls, "reason_filter") {
		t.Fatalf("expected reason_filter preserved, got %+v", propClient1.Diff)
	}
	if len(propClient1.Diff.LostUserInputs) != 2 {
		t.Fatalf("expected 2 lost user inputs (max_rows out of range + reviewer_note removed), got %+v", propClient1.Diff.LostUserInputs)
	}

	propClient2, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:      defID,
		ClientID:          "client-2",
		ProposedRawSource: "title = \"Client 2 Master Draft\"",
		ProposedLayout:    buildGV04TaskTableLayout("Client 2 Master Draft", []string{"failure_reason", "last_failed_at", "id"}, 50, true),
		ChangeSummary:     "client-2 reorder by failure_reason",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(client-2): %v", err)
	}

	// 4. Two clients concurrently accept on the SAME expected PointerVersion=1 -> strictly ONE wins!
	startCh := make(chan struct{})
	type acceptOutcome struct {
		client string
		res    AcceptPresentationProposalResult
		err    error
	}
	results := make(chan acceptOutcome, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	runAccept := func(client string, propID string) {
		defer wg.Done()
		<-startCh
		r, aErr := eng.AcceptPresentationRevisionProposal(owner, AcceptPresentationProposalRequest{
			ProposalID:             propID,
			ExpectedPointerVersion: 1,
			ClientID:               client,
		})
		results <- acceptOutcome{client: client, res: r, err: aErr}
	}
	go runAccept("client-1", propClient1.ProposalID)
	go runAccept("client-2", propClient2.ProposalID)
	close(startCh)
	wg.Wait()
	close(results)

	var wins, conflicts int
	var loserPropID string
	for out := range results {
		if out.err == nil {
			wins++
			if out.res.ActivePointer.PointerVersion != 2 || out.res.ActivePointer.ActivePresentationRev != 2 {
				t.Fatalf("winner unexpected pointer state: %+v", out.res.ActivePointer)
			}
			if out.res.ActivePointer.ActiveSnapshotID != created.Snapshot.SnapshotID {
				t.Fatalf("presentation revision must NEVER change ActiveSnapshotID")
			}
		} else if errors.Is(out.err, ErrPresentationVersionConflict) {
			conflicts++
			if !out.res.DraftPreserved || out.res.Proposal.Status != model.ProposalStatusConflict {
				t.Fatalf("losing client draft must be preserved as conflict: %+v", out.res)
			}
			loserPropID = out.res.Proposal.ProposalID
		} else {
			t.Fatalf("unexpected error from %s: %v", out.client, out.err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected exactly 1 win and 1 conflict, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Confirm losing client's draft is durably preserved in storage for reload/save-as.
	persistedLoser, ok, err := eng.store.GetGeneratedViewRevisionProposal(loserPropID)
	if err != nil || !ok || !persistedLoser.ConflictDraftPreserved || persistedLoser.ProposedLayout.Title == "" {
		t.Fatalf("losing draft not durably preserved: ok=%v err=%v prop=%+v", ok, err, persistedLoser)
	}

	// Historical message binding STILL resolves to rev 1 & snap 1, and old rev 1 is still locatable!
	hist, err := eng.store.ResolveHistoricalGeneratedView(src)
	if err != nil {
		t.Fatalf("ResolveHistoricalGeneratedView: %v", err)
	}
	if hist.Presentation.Revision != 1 || hist.Snapshot.SnapshotID != created.Snapshot.SnapshotID {
		t.Fatalf("historical message drifted after presentation accept: rev=%d snap=%s", hist.Presentation.Revision, hist.Snapshot.SnapshotID)
	}
	rev1, okRev1, err := eng.store.GetGeneratedViewDefinitionRevision(defID, 1)
	if err != nil || !okRev1 || rev1.Layout.Title != "Failed Tasks v1" {
		t.Fatalf("old definition rev 1 must remain locatable: ok=%v err=%v rev=%+v", okRev1, err, rev1)
	}

	// 5. Rollback switches ActivePresentationRev back to 1 via expected PointerVersion=2 (snapshot unchanged!).
	if _, err := eng.RollbackPresentationRevision(owner, RollbackPresentationRequest{
		DefinitionID:           defID,
		TargetRevision:         1,
		ExpectedPointerVersion: 1, // stale!
	}); !errors.Is(err, ErrPresentationVersionConflict) {
		t.Fatalf("expected ErrPresentationVersionConflict on stale rollback, got %v", err)
	}
	rolledPtr, err := eng.RollbackPresentationRevision(owner, RollbackPresentationRequest{
		DefinitionID:           defID,
		TargetRevision:         1,
		ExpectedPointerVersion: 2,
	})
	if err != nil {
		t.Fatalf("RollbackPresentationRevision: %v", err)
	}
	if rolledPtr.ActivePresentationRev != 1 || rolledPtr.PointerVersion != 3 || rolledPtr.ActiveSnapshotID != created.Snapshot.SnapshotID {
		t.Fatalf("unexpected rollback pointer state: %+v", rolledPtr)
	}
	// Rev 2 still exists in revision history!
	if _, okRev2, _ := eng.store.GetGeneratedViewDefinitionRevision(defID, 2); !okRev2 {
		t.Fatalf("expected rev 2 to remain locatable after rollback")
	}
}

// TestGV04_1_RevocationImmediatelyRejectsOldFrozenRefs verifies GV-04-1:
//   - Revoking a view grant or object/snapshot access immediately rejects previously frozen refs
//     with NeedsRelocate=true, never silently drifting to another object, while leaving the
//     immutable factual snapshot record completely unmodified.
func TestGV04_1_RevocationImmediatelyRejectsOldFrozenRefs(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-revoke"}

	mainNode, _, _ := eng.store.ResolveSegmentOrRef("main")
	msg, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "Create view for revocation check",
		Speaker:   model.SpeakerMaster,
	})
	src := model.GeneratedViewSourceKey{WorkspaceID: "ws-rev", SegmentID: mainNode.SegmentID, MessageID: msg.Message.ID, BlockID: "dv-0"}
	created, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: src,
		RawSource: "title = \"Revocable View\"",
		Layout:    buildGV04TaskTableLayout("Revocable View", []string{"id", "failure_reason"}, 10, false),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment: %v", err)
	}
	snapBeforeJSON, _ := json.Marshal(created.Snapshot)

	// Issue a scoped CallerAppView grant and freeze a reference under it.
	viewGrant, err := eng.auth.IssueViewGrant("view-panel-1", "ws-rev", []model.ActionName{model.ActionTaskList}, []string{created.Definition.DefinitionID, "task-A"})
	if err != nil {
		t.Fatalf("IssueViewGrant: %v", err)
	}
	refByView, err := eng.FreezeTargetForRequest(viewGrant.Identity, FreezeGeneratedViewRefRequest{
		RequestID:        "req-view-grant-1",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-rev",
		RequestSegmentID: mainNode.SegmentID,
		DefinitionID:     created.Definition.DefinitionID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-A", WorkspaceID: "ws-rev", AttemptNo: 3},
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest(viewGrant): %v", err)
	}
	if _, err := eng.ResolveFrozenViewRef(viewGrant.Identity, ResolveFrozenViewRefRequest{RefID: refByView.RefID}); err != nil {
		t.Fatalf("ResolveFrozenViewRef before revocation: %v", err)
	}

	// Master revokes the view grant.
	if _, err := eng.RevokeGeneratedViewAccess(owner, RevokeViewAccessRequest{
		GrantID: viewGrant.Identity.GrantID,
		Reason:  "owner revoked view panel grant",
	}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess(grant): %v", err)
	}
	// Both the view caller AND owner trying to resolve the grant-bound old ref fail closed!
	if _, err := eng.ResolveFrozenViewRef(viewGrant.Identity, ResolveFrozenViewRefRequest{RefID: refByView.RefID}); !errors.Is(err, ErrViewRefUnauthorized) {
		t.Fatalf("expected ErrViewRefUnauthorized for revoked view caller, got %v", err)
	}
	resRevoked, err := eng.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{RefID: refByView.RefID})
	if !errors.Is(err, ErrViewRefRevoked) || !resRevoked.NeedsRelocate {
		t.Fatalf("expected ErrViewRefRevoked + NeedsRelocate=true for revoked grant ref, got err=%v res=%+v", err, resRevoked)
	}

	// Owner freezes a ref on task-A, then revokes object task-A access -> immediately rejected!
	refOwner, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-owner-task-a",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-rev",
		RequestSegmentID: mainNode.SegmentID,
		DefinitionID:     created.Definition.DefinitionID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-A", WorkspaceID: "ws-rev", AttemptNo: 3},
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest(owner): %v", err)
	}
	if _, err := eng.RevokeGeneratedViewAccess(owner, RevokeViewAccessRequest{
		ObjectID:    "task-A",
		WorkspaceID: "ws-rev",
		Reason:      "task-A access revoked",
	}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess(object): %v", err)
	}
	resObjRevoked, err := eng.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{RefID: refOwner.RefID})
	if !errors.Is(err, ErrViewRefRevoked) || !resObjRevoked.NeedsRelocate {
		t.Fatalf("expected ErrViewRefRevoked + NeedsRelocate=true after object revocation, got err=%v res=%+v", err, resObjRevoked)
	}

	// Immutable factual snapshot record in bbolt must remain 100% unchanged byte-for-byte!
	snapAfter, ok, err := eng.store.GetGeneratedViewSnapshot(created.Snapshot.SnapshotID)
	if err != nil || !ok {
		t.Fatalf("GetGeneratedViewSnapshot: ok=%v err=%v", ok, err)
	}
	snapAfterJSON, _ := json.Marshal(snapAfter)
	if string(snapBeforeJSON) != string(snapAfterJSON) {
		t.Fatalf("revocation mutated immutable factual snapshot:\nbefore=%s\nafter=%s", string(snapBeforeJSON), string(snapAfterJSON))
	}
}

// TestGV04_2_ForkAnchorControlSwitchSealHotMergeJoinAndDiscardedBranchIsolation verifies GV-04-2 & D159-D165:
//   - Fork anchor (ForkFromMsgID): pre-anchor view reachable; post-anchor view & post-anchor hot-merge UNREACHABLE.
//   - Unmerged branches & cancelled/discarded branches are UNREACHABLE (even via pinned entries).
//   - Control switch / takeover bumps ControlVersion and rejects stale view control epochs.
//   - Late background receipts archive under original provenance and preserve foreground head.
//   - Hot merge targets latest main head (after passive preemption) and makes sealed merged views reachable.
//   - Rotate-merge (multi-parent join segment) exposes sealed parent + merged branches, excludes unmerged/cancelled.
//   - Sealing a segment makes its Markdown archive bytes bit-for-bit immutable (SHA-256 verified)
//     across presentation revisions, rollbacks, refreshes, frozen refs, and historical replays.
func TestGV04_2_ForkAnchorControlSwitchSealHotMergeJoinAndDiscardedBranchIsolation(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-dag"}

	// Create workspace ws-alpha so forks can bind cleanly to it.
	wsAlphaDir := filepath.Join(t.TempDir(), "ws-alpha")
	if err := os.MkdirAll(wsAlphaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsAlpha, _, err := eng.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: wsAlphaDir,
		Name:     "ws-alpha",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}

	s1, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}

	// S1#001 (pre-fork) -> View V_pre
	msgPre, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1.SegmentID,
		Text:      "Pre-fork message #001",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(pre): %v", execErr)
	}
	srcPre := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: s1.SegmentID, MessageID: msgPre.Message.ID, BlockID: "dv-pre"}
	vPre, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcPre,
		RawSource: "title = \"Pre-Fork Card\"",
		Layout:    deepui.Project("title = \"Pre-Fork Card\"\nroot = Metric(\"Count\", 3)", deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(V_pre): %v", err)
	}

	// Fork T1 from S1 anchored at S1#001!
	forkT1, grantT1, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleTask,
		WorkspaceID:     wsAlpha.ID,
		ForkFromMsgID:   msgPre.Message.ID,
		Brief:           "Investigate failure from pre-fork state",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant(T1): %v", execErr)
	}
	t1 := forkT1.Segment
	callerT1 := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        t1.SegmentID + "/" + grantT1.AttemptID,
		SegmentID: t1.SegmentID,
		AttemptID: grantT1.AttemptID,
		Scope:     grantT1.Scope,
		Workspace: wsAlpha.ID,
	}

	// S1#002 (POST-FORK!) -> View V_post (must NOT be reachable from T1!)
	msgPost, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1.SegmentID,
		Text:      "Post-fork message #002",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(post): %v", execErr)
	}
	srcPost := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: s1.SegmentID, MessageID: msgPost.Message.ID, BlockID: "dv-post"}
	vPost, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcPost,
		RawSource: "title = \"Post-Fork Card\"",
		Layout:    deepui.Project("title = \"Post-Fork Card\"\nroot = Metric(\"Secret\", 9)", deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(V_post): %v", err)
	}

	// Verify Fork Anchor Isolation: T1 CAN resolve V_pre, CANNOT resolve V_post!
	if resPre, err := eng.ResolveGeneratedViewInSegment(callerT1, ResolveViewInSegmentRequest{
		SourceKey: &srcPre,
		Mode:      model.GeneratedViewReadHistorical,
	}); err != nil || resPre.DefinitionID != vPre.Definition.DefinitionID {
		t.Fatalf("T1 should reach pre-fork V_pre (%s): err=%v got=%s", vPre.Definition.DefinitionID, err, resPre.DefinitionID)
	}
	if _, err := eng.ResolveGeneratedViewInSegment(callerT1, ResolveViewInSegmentRequest{
		SourceKey:       &srcPost,
		Mode:            model.GeneratedViewReadHistorical,
		FromPinnedEntry: true, // even pinned entry must NOT bypass fork anchor!
	}); !errors.Is(err, ErrViewRefPostForkAnchor) {
		t.Fatalf("T1 must NOT reach post-fork V_post (even pinned): got %v", err)
	}

	// Post-fork hot merge into S1 (at S1#003 > T1's fork anchor S1#001):
	// Fork B_late from S1, create view V_late, seal B_late, hot-merge B_late into S1.
	forkBLate, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/late-merge",
		WorkspaceID:     wsAlpha.ID,
		Brief:           "Late branch merged after T1 forked",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant(B_late): %v", execErr)
	}
	msgBLate, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkBLate.Segment.SegmentID,
		Text:      "Late branch findings",
		Speaker:   model.SpeakerMaster,
	})
	srcBLate := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: forkBLate.Segment.SegmentID, MessageID: msgBLate.Message.ID, BlockID: "dv-late"}
	if _, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcBLate,
		RawSource: "title = \"Late Merged Card\"",
		Layout:    deepui.Project("title = \"Late Merged Card\"\nroot = Metric(\"Late\", 1)", deepui.ProjectOptions{}),
	}); err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(V_late): %v", err)
	}
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: forkBLate.Segment.SegmentID, Summary: "late branch sealed"}); execErr != nil {
		t.Fatalf("SealSegment(B_late): %v", execErr)
	}
	if _, execErr := eng.MergeSegment(owner, model.SegmentMergeRequest{SourceSegmentID: forkBLate.Segment.SegmentID, TargetRef: "main"}); execErr != nil {
		t.Fatalf("MergeSegment(B_late -> main): %v", execErr)
	}
	// S1 (main) CAN reach V_late, while T1 (forked at S1#001 before the merge at S1#003) CANNOT!
	if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcBLate,
		ViewerSegmentID: s1.SegmentID,
		Mode:            model.GeneratedViewReadHistorical,
	}); err != nil {
		t.Fatalf("S1 should reach merged V_late: %v", err)
	}
	if _, err := eng.ResolveGeneratedViewInSegment(callerT1, ResolveViewInSegmentRequest{
		SourceKey: &srcBLate,
		Mode:      model.GeneratedViewReadHistorical,
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("T1 must NOT reach branch hot-merged into S1 AFTER T1's fork anchor: got %v", err)
	}

	// Create an UNMERGED branch U and a CANCELLED/DISCARDED branch C, each with its own view.
	forkU, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/unmerged-exp",
		WorkspaceID:     wsAlpha.ID,
		Brief:           "Unmerged experiment",
	})
	msgU, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkU.Segment.SegmentID,
		Text:      "Unmerged experiment result",
		Speaker:   model.SpeakerMaster,
	})
	srcU := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: forkU.Segment.SegmentID, MessageID: msgU.Message.ID, BlockID: "dv-u"}
	if _, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcU,
		RawSource: "title = \"Unmerged Card\"",
		Layout:    deepui.Project("title = \"Unmerged Card\"\nroot = Metric(\"Exp\", 42)", deepui.ProjectOptions{}),
	}); err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(U): %v", err)
	}

	forkC, grantC, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/discarded-exp",
		WorkspaceID:     wsAlpha.ID,
		Brief:           "Discarded branch",
	})
	msgC, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkC.Segment.SegmentID,
		Text:      "Discarded experiment result",
		Speaker:   model.SpeakerMaster,
	})
	srcC := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: forkC.Segment.SegmentID, MessageID: msgC.Message.ID, BlockID: "dv-c"}
	if _, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcC,
		RawSource: "title = \"Discarded Card\"",
		Layout:    deepui.Project("title = \"Discarded Card\"\nroot = Metric(\"Trash\", 0)", deepui.ProjectOptions{}),
	}); err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(C): %v", err)
	}
	if _, execErr := eng.CancelSegment(owner, model.SegmentControlRequest{SegmentID: forkC.Segment.SegmentID, Reason: "abandoned"}); execErr != nil {
		t.Fatalf("CancelSegment(C): %v", execErr)
	}
	callerC := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        forkC.Segment.SegmentID + "/" + grantC.AttemptID,
		SegmentID: forkC.Segment.SegmentID,
		AttemptID: grantC.AttemptID,
		Scope:     grantC.Scope,
		Workspace: wsAlpha.ID,
	}
	if _, err := eng.ResolveGeneratedViewInSegment(callerC, ResolveViewInSegmentRequest{SourceKey: &srcC}); !errors.Is(err, ErrViewRefUnauthorized) {
		t.Fatalf("cancelled branch attempt token must be revoked, got %v", err)
	}
	if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcU,
		ViewerSegmentID: s1.SegmentID,
		FromPinnedEntry: true,
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("main must NOT reach unmerged branch U (even pinned): got %v", err)
	}
	if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcC,
		ViewerSegmentID: s1.SegmentID,
		FromPinnedEntry: true,
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("main must NOT reach cancelled branch C: got %v", err)
	}

	// Create view V_t1 inside T1, freeze a ref on T1 at ControlVersion=1, then master takes over T1 (ControlVersion -> 2).
	msgT1, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: t1.SegmentID,
		Text:      "T1 analysis card",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(T1): %v", execErr)
	}
	srcT1 := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: t1.SegmentID, MessageID: msgT1.Message.ID, BlockID: "dv-t1"}
	vT1, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcT1,
		RawSource: "title = \"T1 Card v1\"",
		Layout:    buildGV04TaskTableLayout("T1 Card v1", []string{"id", "failure_reason"}, 10, false),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(V_t1): %v", err)
	}
	frozenOnT1, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-t1-before-takeover",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      wsAlpha.ID,
		RequestSegmentID: t1.SegmentID,
		DefinitionID:     vT1.Definition.DefinitionID,
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest(T1): %v", err)
	}
	expV1 := int64(1)
	if _, execErr := eng.TakeoverSegment(owner, model.SegmentControlRequest{
		SegmentID:       t1.SegmentID,
		ExpectedVersion: &expV1,
		Reason:          "master takeover",
	}); execErr != nil {
		t.Fatalf("TakeoverSegment(T1): %v", execErr)
	}
	// Stale control epoch must be rejected when enforcing control version!
	if _, err := eng.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RefID:                 frozenOnT1.RefID,
		ViewerSegmentID:       t1.SegmentID,
		EnforceControlVersion: true,
	}); !errors.Is(err, ErrViewRefControlConflict) {
		t.Fatalf("expected ErrViewRefControlConflict after takeover control bump, got %v", err)
	}
	// Release T1 back so it can seal & merge cleanly.
	expV2 := int64(2)
	if _, execErr := eng.ReleaseSegment(owner, model.SegmentControlRequest{
		SegmentID:       t1.SegmentID,
		ExpectedVersion: &expV2,
		Controller:      "master",
	}); execErr != nil {
		t.Fatalf("ReleaseSegment(T1): %v", execErr)
	}

	// Seal T1 and record exact SHA-256 of its sealed Markdown archive file!
	sealedT1, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: t1.SegmentID,
		Summary:   "T1 finished analysis cleanly",
	})
	if execErr != nil {
		t.Fatalf("SealSegment(T1): %v", execErr)
	}
	if sealedT1.MarkdownPath == "" {
		t.Fatalf("expected sealed T1 markdown path on disk")
	}
	t1HashBefore := sha256File(t, sealedT1.MarkdownPath)

	// Sealed T1 MUST reject new views & reject its revoked attempt credential!
	if _, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: t1.SegmentID, MessageID: t1.SegmentID + "#099", BlockID: "dv-illegal"},
		RawSource: "title = \"Illegal\"",
		Layout:    buildGV04TaskTableLayout("Illegal", []string{"id"}, 10, false),
	}); !errors.Is(err, ErrViewRefSegmentSealed) {
		t.Fatalf("expected ErrViewRefSegmentSealed when creating view on sealed segment, got %v", err)
	}
	if _, err := eng.ResolveGeneratedViewInSegment(callerT1, ResolveViewInSegmentRequest{SourceKey: &srcT1}); !errors.Is(err, ErrViewRefUnauthorized) {
		t.Fatalf("sealed T1 attempt credential must be revoked, got %v", err)
	}

	// Passive-preempt S1 -> new foreground main head S2 (D163), then record a late background receipt for S1.
	demotedS1, s2, _, _, err := eng.store.PreemptForegroundSegmentAtomic("main", model.SegmentNode{}, "", "master_interrupt")
	if err != nil {
		t.Fatalf("PreemptForegroundSegmentAtomic: %v", err)
	}
	bgReceipt, err := eng.RecordBackgroundViewReceipt(owner, BackgroundViewReceiptRequest{
		SourceSegmentID: demotedS1.SegmentID,
		DefinitionID:    vPost.Definition.DefinitionID,
		SnapshotID:      vPost.Snapshot.SnapshotID,
		ObjectRef:       &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-bg", WorkspaceID: wsAlpha.ID, AttemptNo: 2},
		AttemptID:       "att-bg-2",
		AttemptNo:       2,
		Summary:         "late background receipt with Bearer supersecrettoken12345",
	})
	if err != nil {
		t.Fatalf("RecordBackgroundViewReceipt: %v", err)
	}
	if !bgReceipt.ForegroundPreserved || bgReceipt.ForegroundSegmentID != s2.SegmentID {
		t.Fatalf("background receipt must preserve foreground head S2: %+v", bgReceipt)
	}
	if strings.Contains(bgReceipt.Summary, "supersecrettoken12345") {
		t.Fatalf("background receipt summary leaked secret: %q", bgReceipt.Summary)
	}
	headNow, _, _ := eng.store.ResolveSegmentOrRef("main")
	if headNow.SegmentID != s2.SegmentID {
		t.Fatalf("background receipt altered foreground main head: got %s want %s", headNow.SegmentID, s2.SegmentID)
	}

	// Hot merge T1 -> "main" MUST target latest main head S2 (NOT stale S1)!
	if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcT1,
		ViewerSegmentID: s2.SegmentID,
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("S2 must NOT see T1 before hot merge, got %v", err)
	}
	mergeResp, execErr := eng.MergeSegment(owner, model.SegmentMergeRequest{
		SourceSegmentID: t1.SegmentID,
		TargetRef:       "main",
	})
	if execErr != nil {
		t.Fatalf("MergeSegment(T1 -> main): %v", execErr)
	}
	if mergeResp.Target.SegmentID != s2.SegmentID {
		t.Fatalf("hot merge must target latest main head S2=%s, got %s", s2.SegmentID, mergeResp.Target.SegmentID)
	}
	// After hot merge, S2 CAN resolve V_t1!
	if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcT1,
		ViewerSegmentID: s2.SegmentID,
	}); err != nil {
		t.Fatalf("S2 should reach V_t1 after hot merge: %v", err)
	}

	// Rotate-merge (join segment S3) combining sealed S2 + sealed branch B_join.
	forkBJoin, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s2.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/join-peer",
		WorkspaceID:     wsAlpha.ID,
		Brief:           "Peer branch for join segment",
	})
	msgBJoin, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkBJoin.Segment.SegmentID,
		Text:      "Join peer report",
		Speaker:   model.SpeakerMaster,
	})
	srcBJoin := model.GeneratedViewSourceKey{WorkspaceID: wsAlpha.ID, SegmentID: forkBJoin.Segment.SegmentID, MessageID: msgBJoin.Message.ID, BlockID: "dv-join"}
	if _, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcBJoin,
		RawSource: "title = \"Join Peer Card\"",
		Layout:    deepui.Project("title = \"Join Peer Card\"\nroot = Metric(\"Peer\", 7)", deepui.ProjectOptions{}),
	}); err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(B_join): %v", err)
	}
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: forkBJoin.Segment.SegmentID, Summary: "join peer sealed"}); execErr != nil {
		t.Fatalf("SealSegment(B_join): %v", execErr)
	}
	_, s3, _, _, err := eng.store.RotateMergeSegmentAtomic(
		[]string{forkBJoin.Segment.SegmentID},
		"main",
		model.SegmentHandoff{Source: "core-checkpoint", Summary: "S2 rotated into join S3"},
		model.SegmentNode{},
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("RotateMergeSegmentAtomic: %v", err)
	}
	// From join segment S3: V_pre, V_t1, and V_join are ALL reachable; unmerged U and cancelled C are STILL unreachable!
	for name, sk := range map[string]model.GeneratedViewSourceKey{"V_pre": srcPre, "V_t1": srcT1, "V_join": srcBJoin} {
		if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
			SourceKey:       &sk,
			ViewerSegmentID: s3.SegmentID,
		}); err != nil {
			t.Fatalf("join segment S3 should reach %s: %v", name, err)
		}
	}
	for name, sk := range map[string]model.GeneratedViewSourceKey{"U": srcU, "C": srcC} {
		if _, err := eng.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
			SourceKey:       &sk,
			ViewerSegmentID: s3.SegmentID,
			FromPinnedEntry: true,
		}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
			t.Fatalf("join segment S3 must NOT reach %s: got %v", name, err)
		}
	}

	// Mutate presentation revision + rollback + historical replay on V_t1 (anchored in sealed T1),
	// then verify sealed T1's Markdown archive bytes on disk are 100% BIT-FOR-BIT IDENTICAL!
	propT1, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:    vT1.Definition.DefinitionID,
		ViewerSegmentID: s3.SegmentID,
		ProposedLayout:  buildGV04TaskTableLayout("T1 Card Reordered", []string{"failure_reason", "id"}, 10, false),
		ChangeSummary:   "reorder columns after seal",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision(V_t1): %v", err)
	}
	if _, err := eng.AcceptPresentationRevisionProposal(owner, AcceptPresentationProposalRequest{
		ProposalID:             propT1.ProposalID,
		ExpectedPointerVersion: 1,
		ViewerSegmentID:        s3.SegmentID,
	}); err != nil {
		t.Fatalf("AcceptPresentationRevisionProposal(V_t1): %v", err)
	}
	if _, err := eng.RollbackPresentationRevision(owner, RollbackPresentationRequest{
		DefinitionID:           vT1.Definition.DefinitionID,
		TargetRevision:         1,
		ExpectedPointerVersion: 2,
		ViewerSegmentID:        s3.SegmentID,
	}); err != nil {
		t.Fatalf("RollbackPresentationRevision(V_t1): %v", err)
	}
	replayT1, err := eng.ReplayHistoricalGeneratedView(owner, srcT1, s3.SegmentID)
	if err != nil {
		t.Fatalf("ReplayHistoricalGeneratedView(V_t1): %v", err)
	}
	if replayT1.Resolved.Presentation.Revision != 1 || replayT1.Resolved.Snapshot.SnapshotID != vT1.Snapshot.SnapshotID || replayT1.QueryExecuted || replayT1.ModelTurns != 0 {
		t.Fatalf("historical replay of sealed T1 view violated immutability/zero-exec: %+v", replayT1)
	}
	t1HashAfter := sha256File(t, sealedT1.MarkdownPath)
	if t1HashBefore != t1HashAfter {
		t.Fatalf("sealed segment archive bytes changed! before=%s after=%s", t1HashBefore, t1HashAfter)
	}
}

// TestGV04_2_CrossWorkspaceIsolationSanitizedHandoffReplayDreamAndRestartDurability verifies:
//   - Cross-workspace switching & restricted segment workspace scope isolation (pinned entries never bypass).
//   - Sanitized handoff carries only redacted summary & non-granting provenance (zero selection/form/grant leakage).
//   - Historical replay & Dream view scan execute ZERO queries, ZERO ACP model turns, ZERO rule registrations,
//     and Dream sees ONLY main-reachable sealed segments (never active, unmerged, or cancelled segments).
//   - Restart durability: frozen refs, proposals, revocations, background receipts, and DAG isolation survive
//     closing and reopening Engine on the same DataDir; index rebuild restores topology without restoring grants.
func TestGV04_2_CrossWorkspaceIsolationSanitizedHandoffReplayDreamAndRestartDurability(t *testing.T) {
	dataDir := t.TempDir()
	baseTime := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	eng1, acpFac1 := startGV04TestEngine(t, dataDir, func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-iso"}

	wsDirA := filepath.Join(t.TempDir(), "ws-a")
	wsDirB := filepath.Join(t.TempDir(), "ws-b")
	_ = os.MkdirAll(wsDirA, 0o755)
	_ = os.MkdirAll(wsDirB, 0o755)
	wsA, _, err := eng1.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirA, Name: "ws-a"})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace(A): %v", err)
	}
	wsB, _, err := eng1.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirB, Name: "ws-b"})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace(B): %v", err)
	}

	s1, _, _ := eng1.store.ResolveSegmentOrRef("main")
	msgA, _ := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1.SegmentID,
		Text:      "WS-A report with secret Bearer my_super_secret_token_99999",
		Speaker:   model.SpeakerMaster,
	})
	layoutSecret := buildGV04TaskTableLayout("WS-A Card", []string{"id", "failure_reason"}, 10, true)
	layoutSecret.RedactedSummary = "Summary with Bearer secret_bearer_token_12345 and DOROTHY_OWNER_TOKEN=owner_secret_xyz and sk-secretkey123456789"
	srcA := model.GeneratedViewSourceKey{WorkspaceID: wsA.ID, SegmentID: s1.SegmentID, MessageID: msgA.Message.ID, BlockID: "dv-a"}
	viewA, err := eng1.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcA,
		RawSource: "title = \"WS-A Card\"",
		Layout:    layoutSecret,
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(A): %v", err)
	}

	// Freeze ref on WS-A with selection anchor & grant, then verify WS-B restricted segment CANNOT resolve it!
	viewGrantA, err := eng1.auth.IssueViewGrant("view-ws-a", wsA.ID, []model.ActionName{model.ActionTaskList}, []string{viewA.Definition.DefinitionID})
	if err != nil {
		t.Fatalf("IssueViewGrant: %v", err)
	}
	frozenA, err := eng1.FreezeTargetForRequest(viewGrantA.Identity, FreezeGeneratedViewRefRequest{
		RequestID:        "req-persist-ws-a",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      wsA.ID,
		RequestSegmentID: s1.SegmentID,
		DefinitionID:     viewA.Definition.DefinitionID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-A", WorkspaceID: wsA.ID, AttemptNo: 3, Field: "failure_reason"},
		SelectionAnchor:  "SENSITIVE_SELECTION_ANCHOR_ROW_3",
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest(A): %v", err)
	}

	// Fork a WS-B restricted branch segment from main.
	forkB, grantB, execErr := eng1.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/ws-b-isolated",
		WorkspaceID:     wsB.ID,
		Brief:           "WS-B isolated work",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant(WS-B): %v", execErr)
	}
	callerB := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        forkB.Segment.SegmentID + "/" + grantB.AttemptID,
		SegmentID: forkB.Segment.SegmentID,
		AttemptID: grantB.AttemptID,
		Scope:     grantB.Scope,
		Workspace: wsB.ID,
	}
	if _, err := eng1.ResolveFrozenViewRef(callerB, ResolveFrozenViewRefRequest{
		RefID:           frozenA.RefID,
		FromPinnedEntry: true,
	}); !errors.Is(err, ErrViewRefWorkspaceOutOfScope) {
		t.Fatalf("WS-B restricted segment must NOT resolve WS-A frozen ref (even pinned): got %v", err)
	}
	if _, err := eng1.ResolveGeneratedViewInSegment(callerB, ResolveViewInSegmentRequest{
		SourceKey:       &srcA,
		FromPinnedEntry: true,
	}); !errors.Is(err, ErrViewRefWorkspaceOutOfScope) {
		t.Fatalf("WS-B restricted segment must NOT resolve WS-A view: got %v", err)
	}

	// Verify BuildSanitizedViewHandoff strips secrets, selection anchors, form values, and grants!
	handoffRefs, err := eng1.BuildSanitizedViewHandoff(owner, s1.SegmentID)
	if err != nil {
		t.Fatalf("BuildSanitizedViewHandoff: %v", err)
	}
	if len(handoffRefs) != 1 {
		t.Fatalf("expected 1 handoff ref, got %d", len(handoffRefs))
	}
	if handoffRefs[0].GrantsAuthority {
		t.Fatalf("handoff ref must NEVER grant authority")
	}
	rawHandoffJSON, _ := json.Marshal(handoffRefs)
	handoffStr := string(rawHandoffJSON)
	for _, forbidden := range []string{
		"secret_bearer_token_12345",
		"owner_secret_xyz",
		"sk-secretkey123456789",
		"SENSITIVE_SELECTION_ANCHOR_ROW_3",
		viewGrantA.Identity.GrantID,
		viewGrantA.Token,
	} {
		if strings.Contains(handoffStr, forbidden) {
			t.Fatalf("sanitized handoff leaked forbidden data %q in %s", forbidden, handoffStr)
		}
	}

	// Setup Dream topology:
	//   - Rotate main: seal S1 (which has View A) -> new active main head S2 (which has active View S2).
	//   - Fork & seal branch M (with View M), hot-merge M into S2.
	//   - Fork unmerged branch U (sealed, with View U, NOT merged into main).
	//   - Fork cancelled branch C (with View C, cancelled).
	_, s2, _, _, err := eng1.store.AdvanceMainSegmentForRotationAtomic(
		s1.SegmentID,
		"seg-main-rotated-2",
		&model.SegmentHandoff{Source: "core-checkpoint", Summary: "S1 sealed on rotation"},
		model.SegmentNode{},
	)
	if err != nil {
		t.Fatalf("AdvanceMainSegmentForRotationAtomic: %v", err)
	}
	msgS2, _ := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s2.SegmentID,
		Text:      "Active unsealed S2 view",
		Speaker:   model.SpeakerMaster,
	})
	srcS2 := model.GeneratedViewSourceKey{WorkspaceID: wsA.ID, SegmentID: s2.SegmentID, MessageID: msgS2.Message.ID, BlockID: "dv-s2"}
	if _, err := eng1.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcS2,
		RawSource: "title = \"Active S2 Card\"",
		Layout:    deepui.Project("title = \"Active S2 Card\"\nroot = Metric(\"Live\", 1)", deepui.ProjectOptions{}),
	}); err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(S2): %v", err)
	}

	forkM, _, _ := eng1.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s2.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/dream-merged",
		WorkspaceID:     wsA.ID,
		Brief:           "Merged branch for Dream",
	})
	msgM, _ := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkM.Segment.SegmentID,
		Text:      "Merged branch view",
		Speaker:   model.SpeakerMaster,
	})
	srcM := model.GeneratedViewSourceKey{WorkspaceID: wsA.ID, SegmentID: forkM.Segment.SegmentID, MessageID: msgM.Message.ID, BlockID: "dv-m"}
	viewM, err := eng1.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcM,
		RawSource: "title = \"Merged M Card\"",
		Layout:    deepui.Project("title = \"Merged M Card\"\nroot = Metric(\"M\", 5)", deepui.ProjectOptions{}),
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(M): %v", err)
	}
	_, _ = eng1.SealSegment(owner, model.SegmentSealRequest{SegmentID: forkM.Segment.SegmentID, Summary: "M sealed"})
	_, _ = eng1.MergeSegment(owner, model.SegmentMergeRequest{SourceSegmentID: forkM.Segment.SegmentID, TargetRef: "main"})

	forkUnmerged, _, _ := eng1.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s2.SegmentID,
		Role:            model.SegmentRoleBranch,
		BranchRef:       "branch/dream-unmerged",
		WorkspaceID:     wsA.ID,
		Brief:           "Unmerged branch hidden from Dream",
	})
	msgUnm, _ := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkUnmerged.Segment.SegmentID,
		Text:      "Unmerged sealed view",
		Speaker:   model.SpeakerMaster,
	})
	srcUnm := model.GeneratedViewSourceKey{WorkspaceID: wsA.ID, SegmentID: forkUnmerged.Segment.SegmentID, MessageID: msgUnm.Message.ID, BlockID: "dv-unm"}
	viewUnm, _ := eng1.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcUnm,
		RawSource: "title = \"Unmerged Dream Hidden\"",
		Layout:    deepui.Project("title = \"Unmerged Dream Hidden\"\nroot = Metric(\"Hidden\", 1)", deepui.ProjectOptions{}),
	})
	_, _ = eng1.SealSegment(owner, model.SegmentSealRequest{SegmentID: forkUnmerged.Segment.SegmentID, Summary: "unmerged sealed"})

	// Run Dream scan & historical replay: verify ZERO ACP starts, ZERO query executions, ZERO rule registrations!
	acpCountBefore := len(acpFac1.clients)
	rulesBefore, _ := eng1.store.ListReflexRules(true)
	agreementsBefore, _ := eng1.store.ListAgreements(true)

	dreamScan, err := eng1.CollectDreamReadableViewRefs(owner)
	if err != nil {
		t.Fatalf("CollectDreamReadableViewRefs: %v", err)
	}
	if dreamScan.QueryExecuted || dreamScan.ModelTurns != 0 || dreamScan.RulesRegistered != 0 {
		t.Fatalf("Dream scan must execute zero queries/turns/rules: %+v", dreamScan)
	}
	var seenDefIDs []string
	for _, r := range dreamScan.Refs {
		if r.GrantsAuthority {
			t.Fatalf("Dream ref must never grant authority: %+v", r)
		}
		seenDefIDs = append(seenDefIDs, r.DefinitionID)
	}
	if !slices.Contains(seenDefIDs, viewA.Definition.DefinitionID) || !slices.Contains(seenDefIDs, viewM.Definition.DefinitionID) {
		t.Fatalf("Dream must see sealed S1 (View A) and sealed merged M (View M), got %v", seenDefIDs)
	}
	if slices.Contains(seenDefIDs, viewUnm.Definition.DefinitionID) {
		t.Fatalf("Dream must NEVER see unmerged branch view %s, got %v", viewUnm.Definition.DefinitionID, seenDefIDs)
	}
	for _, r := range dreamScan.Refs {
		if r.SourceKey.SegmentID == s2.SegmentID {
			t.Fatalf("Dream must NEVER see active unsealed main head S2 view: %+v", r)
		}
	}
	// Dream ref resolver must also reject active S2 view directly.
	if _, err := eng1.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcS2,
		ViewerSegmentID: "dream",
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("dream viewer must reject active S2 view, got %v", err)
	}

	replayA, err := eng1.ReplayHistoricalGeneratedView(owner, srcA, s2.SegmentID)
	if err != nil {
		t.Fatalf("ReplayHistoricalGeneratedView: %v", err)
	}
	if replayA.QueryExecuted || replayA.ModelTurns != 0 {
		t.Fatalf("Replay must execute zero queries/turns: %+v", replayA)
	}
	if len(acpFac1.clients) != acpCountBefore {
		t.Fatalf("Dream/replay unexpectedly started ACP clients: before=%d after=%d", acpCountBefore, len(acpFac1.clients))
	}
	rulesAfter, _ := eng1.store.ListReflexRules(true)
	agreementsAfter, _ := eng1.store.ListAgreements(true)
	if len(rulesAfter) != len(rulesBefore) || len(agreementsAfter) != len(agreementsBefore) {
		t.Fatalf("Dream/replay mutated rules or agreements")
	}

	// Revoke viewGrantA BEFORE restart so we verify durable revocation survives restart!
	if _, err := eng1.RevokeGeneratedViewAccess(owner, RevokeViewAccessRequest{
		GrantID: viewGrantA.Identity.GrantID,
		Reason:  "durable revocation before restart",
	}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess: %v", err)
	}
	// Also save a non-revoked frozen ref from owner to verify durable frozen ref resolution after restart!
	frozenPersist, err := eng1.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-survive-restart",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      wsA.ID,
		RequestSegmentID: s2.SegmentID,
		DefinitionID:     viewA.Definition.DefinitionID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "task-persist", WorkspaceID: wsA.ID, AttemptNo: 3, Field: "failure_reason"},
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest(persist): %v", err)
	}

	// Close Engine #1 and restart Engine #2 on the EXACT SAME dataDir!
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	eng2, _ := startGV04TestEngine(t, dataDir, func() time.Time { return baseTime.Add(time.Hour) })

	// 1. Durable frozen ref survives restart intact!
	resAfterRestart, err := eng2.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RequestID: "req-survive-restart",
	})
	if err != nil {
		t.Fatalf("ResolveFrozenViewRef after restart: %v", err)
	}
	if resAfterRestart.Ref.RefID != frozenPersist.RefID ||
		resAfterRestart.Ref.DefinitionID != viewA.Definition.DefinitionID ||
		resAfterRestart.Ref.ObjectRef == nil ||
		resAfterRestart.Ref.ObjectRef.ObjectID != "task-persist" ||
		resAfterRestart.Ref.ObjectRef.AttemptNo != 3 {
		t.Fatalf("frozen ref did not survive restart cleanly: %+v", resAfterRestart)
	}

	// 2. Durable revocation STILL blocks the revoked frozen ref after restart!
	if _, err := eng2.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RefID: frozenA.RefID,
	}); !errors.Is(err, ErrViewRefRevoked) {
		t.Fatalf("revoked frozen ref must remain rejected after restart, got %v", err)
	}

	// 3. Rebuilding segment index from Markdown docs restores topology without restoring revoked grants!
	if _, err := eng2.store.RebuildSegmentIndexFromDocs(eng2.segDocs); err != nil {
		t.Fatalf("RebuildSegmentIndexFromDocs: %v", err)
	}
	if _, err := eng2.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RefID: frozenA.RefID,
	}); !errors.Is(err, ErrViewRefRevoked) {
		t.Fatalf("index rebuild must NOT restore revoked view access, got %v", err)
	}
	// Unmerged branch remains unreachable after restart + rebuild.
	if _, err := eng2.ResolveGeneratedViewInSegment(owner, ResolveViewInSegmentRequest{
		SourceKey:       &srcUnm,
		ViewerSegmentID: s2.SegmentID,
	}); !errors.Is(err, ErrViewRefSegmentUnreachable) {
		t.Fatalf("unmerged branch must remain unreachable after restart, got %v", err)
	}
}

// TestGV04_ReviewRegressions_FailClosedEmptySnapshotRowFilterBoundedMergeAndAtomicControl
// covers all fail-closed boundaries flagged in PR #98 Gemini App review:
//  1. Empty ViewTrustHostVerified snapshot rejects forged ObjectRef (never fails open).
//  2. filterSnapshotRowsForObjectRef excludes rows with missing or non-string "id".
//  3. Bounded parent reachability excludes merged branches whose MergedInto is empty,
//     unparseable, cross-segment, or > fork anchor, while allowing positively proven <= anchor.
//  4. AcceptPresentationRevisionProposal and RollbackPresentationRevision enforce
//     ExpectedControlVersion atomically inside the bbolt write transaction.
func TestGV04_ReviewRegressions_FailClosedEmptySnapshotRowFilterBoundedMergeAndAtomicControl(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return baseTime })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-gemini-reg"}

	s1, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}
	msgEmpty, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1.SegmentID,
		Text:      "Query empty verified result",
		Speaker:   model.SpeakerMaster,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage: %v", execErr)
	}

	// 1. Empty ViewTrustHostVerified snapshot (0 rows, 0 objects) must REJECT any ObjectRef.
	seedGV04VerifiedTaskRun(t, eng.store, "run-empty-1", "ws-empty", s1.SegmentID, owner.ID, "turn-empty", []any{}, baseTime)
	srcEmpty := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-empty",
		SegmentID:   s1.SegmentID,
		MessageID:   msgEmpty.Message.ID,
		BlockID:     "dv-empty",
	}
	emptyView, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcEmpty,
		RawSource: "title = \"Empty Verified\"",
		Layout:    buildGV04TaskTableLayout("Empty Verified", []string{"id", "failure_reason"}, 10, false),
		Bindings: []model.ViewBindingRequest{{
			SourceExecutionID: "run-empty-1",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id", "failure_reason"},
			WorkspaceID:       "ws-empty",
			SegmentID:         s1.SegmentID,
			TurnID:            "turn-empty",
			BlockID:           "dv-empty",
			CallerKind:        owner.Kind,
			CallerID:          owner.ID,
		}},
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment(empty): %v", err)
	}
	if !emptyView.Snapshot.IsVerified() || len(emptyView.Snapshot.Objects) != 0 || len(emptyView.Snapshot.ProjectedRows) != 0 {
		t.Fatalf("expected empty verified snapshot, got %+v", emptyView.Snapshot)
	}
	if _, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-forged-on-empty-verified",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-empty",
		RequestSegmentID: s1.SegmentID,
		DefinitionID:     emptyView.Definition.DefinitionID,
		ObjectRef:        &model.GeneratedViewObjectRef{ObjectKind: "task", ObjectID: "forged-task-999", WorkspaceID: "ws-empty"},
	}); !errors.Is(err, ErrViewRefInvalid) {
		t.Fatalf("expected ErrViewRefInvalid for forged ObjectRef on empty verified snapshot, got %v", err)
	}
	// Freezing the empty card WITHOUT an ObjectRef (whole-card ref) still succeeds.
	if _, err := eng.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-whole-card-empty-verified",
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      "ws-empty",
		RequestSegmentID: s1.SegmentID,
		DefinitionID:     emptyView.Definition.DefinitionID,
	}); err != nil {
		t.Fatalf("whole-card freeze without ObjectRef on empty snapshot should succeed, got %v", err)
	}

	// 2. filterSnapshotRowsForObjectRef must exclude rows missing "id" or having non-string "id".
	mixedSnap := model.GeneratedViewResultSnapshot{
		ProjectedRows: []map[string]model.ProjectedValue{
			{"failure_reason": model.ProjectedString("missing_id_row")},
			{"id": model.ProjectedNumber(123, "123"), "failure_reason": model.ProjectedString("numeric_id_row")},
			{"id": model.ProjectedNull(), "failure_reason": model.ProjectedString("null_id_row")},
			{"id": model.ProjectedString("task-B"), "failure_reason": model.ProjectedString("other_task_row")},
			{"id": model.ProjectedString("task-A"), "failure_reason": model.ProjectedString("target_task_row")},
		},
	}
	matched := filterSnapshotRowsForObjectRef(mixedSnap, &model.GeneratedViewObjectRef{
		ObjectKind: "task",
		ObjectID:   "task-A",
		Field:      "failure_reason",
	})
	if len(matched) != 1 || matched[0]["id"].Str != "task-A" || matched[0]["failure_reason"].Str != "target_task_row" {
		t.Fatalf("filterSnapshotRowsForObjectRef leaked non-matching/missing-id rows: %+v", matched)
	}

	// 3. Bounded parent reachability must fail closed on missing/unparseable/cross-segment MergedInto.
	// Create 4 sealed branches and attach all 4 to S1.MergedSegments with different MergedInto values:
	//   - bProven:     MergedInto = "<s1>#001" (positively <= anchor #002 -> REACHABLE)
	//   - bEmptyMeta:  MergedInto = ""          (missing metadata -> UNREACHABLE)
	//   - bUnparse:    MergedInto = "<s1>"      (no #seq -> UNREACHABLE)
	//   - bCrossSeg:   MergedInto = "other#001" (wrong segment -> UNREACHABLE)
	//   - bAfterFork:  MergedInto = "<s1>#003"  (> anchor #002 -> UNREACHABLE)
	msgAnchor, _ := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1.SegmentID,
		Text:      "Fork anchor #002",
		Speaker:   model.SpeakerMaster,
	})
	makeSealedBranch := func(segID, mergedInto string) model.SegmentNode {
		n, err := eng.store.SaveSegmentNode(model.SegmentNode{
			SegmentID:       segID,
			Ref:             "branch/" + segID,
			Role:            model.SegmentRoleBranch,
			Status:          model.SegmentStatusSealed,
			ParentSegmentID: s1.SegmentID,
			MergedInto:      mergedInto,
			WorkspaceID:     "ws-empty",
			Handoff:         &model.SegmentHandoff{SegmentID: segID, Source: "core-checkpoint", Summary: "sealed " + segID},
		})
		if err != nil {
			t.Fatalf("SaveSegmentNode(%s): %v", segID, err)
		}
		return n
	}
	bProven := makeSealedBranch("seg-b-proven", s1.SegmentID+"#001")
	bEmptyMeta := makeSealedBranch("seg-b-emptymeta", "")
	bUnparse := makeSealedBranch("seg-b-unparse", s1.SegmentID)
	bCrossSeg := makeSealedBranch("seg-b-crossseg", "seg-other#001")
	bAfterFork := makeSealedBranch("seg-b-afterfork", s1.SegmentID+"#003")

	s1Reloaded, _, _ := eng.store.GetSegmentNode(s1.SegmentID)
	s1Reloaded.MergedSegments = append(s1Reloaded.MergedSegments,
		bProven.SegmentID,
		bEmptyMeta.SegmentID,
		bUnparse.SegmentID,
		bCrossSeg.SegmentID,
		bAfterFork.SegmentID,
	)
	if _, err := eng.store.SaveSegmentNode(s1Reloaded); err != nil {
		t.Fatalf("SaveSegmentNode(s1): %v", err)
	}
	childBounded, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1.SegmentID,
		Role:            model.SegmentRoleTask,
		WorkspaceID:     "ws-empty",
		ForkFromMsgID:   msgAnchor.Message.ID, // #002
		Brief:           "Bounded fork for merge-metadata fail-closed test",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", execErr)
	}
	reach, err := eng.store.ComputeSegmentReachability(childBounded.Segment.SegmentID)
	if err != nil {
		t.Fatalf("ComputeSegmentReachability: %v", err)
	}
	if _, ok := reach[bProven.SegmentID]; !ok {
		t.Fatalf("expected positively proven pre-anchor merge %s to be reachable", bProven.SegmentID)
	}
	for _, blocked := range []string{bEmptyMeta.SegmentID, bUnparse.SegmentID, bCrossSeg.SegmentID, bAfterFork.SegmentID} {
		if _, leaked := reach[blocked]; leaked {
			t.Fatalf("bounded parent must fail closed and exclude %s from reachability, got reach=%v", blocked, reach)
		}
	}

	// 4. Atomic ExpectedControlVersion inside AcceptPresentationRevisionProposal & RollbackPresentationRevision.
	prop, err := eng.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:   emptyView.Definition.DefinitionID,
		ProposedLayout: buildGV04TaskTableLayout("Empty Reordered", []string{"failure_reason", "id"}, 10, false),
		ChangeSummary:  "reorder",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision: %v", err)
	}
	wrongCtrlVer := int64(999)
	if _, err := eng.AcceptPresentationRevisionProposal(owner, AcceptPresentationProposalRequest{
		ProposalID:             prop.ProposalID,
		ExpectedPointerVersion: 1,
		ExpectedControlVersion: &wrongCtrlVer,
		ViewerSegmentID:        s1.SegmentID,
	}); !errors.Is(err, ErrViewRefControlConflict) {
		t.Fatalf("expected ErrViewRefControlConflict on stale ExpectedControlVersion in accept, got %v", err)
	}
	// Proposal must still be pending and PointerVersion still 1!
	if ptrNow, _, _ := eng.store.GetGeneratedViewActivePointer(emptyView.Definition.DefinitionID); ptrNow.PointerVersion != 1 {
		t.Fatalf("failed control check mutated pointer version: %+v", ptrNow)
	}
	// Accept with matching control version succeeds!
	s1Latest, s1Br, _ := eng.store.ResolveSegmentOrRef(s1.SegmentID)
	curCtrl := segmentControlVersion(s1Br, s1Latest)
	if _, err := eng.AcceptPresentationRevisionProposal(owner, AcceptPresentationProposalRequest{
		ProposalID:             prop.ProposalID,
		ExpectedPointerVersion: 1,
		ExpectedControlVersion: &curCtrl,
		ViewerSegmentID:        s1.SegmentID,
	}); err != nil {
		t.Fatalf("AcceptPresentationRevisionProposal with matching control version: %v", err)
	}
	// Rollback with stale ExpectedControlVersion fails atomically!
	if _, err := eng.RollbackPresentationRevision(owner, RollbackPresentationRequest{
		DefinitionID:           emptyView.Definition.DefinitionID,
		TargetRevision:         1,
		ExpectedPointerVersion: 2,
		ExpectedControlVersion: &wrongCtrlVer,
		ViewerSegmentID:        s1.SegmentID,
	}); !errors.Is(err, ErrViewRefControlConflict) {
		t.Fatalf("expected ErrViewRefControlConflict on stale ExpectedControlVersion in rollback, got %v", err)
	}
	// Rollback with matching control version succeeds!
	if rolled, err := eng.RollbackPresentationRevision(owner, RollbackPresentationRequest{
		DefinitionID:           emptyView.Definition.DefinitionID,
		TargetRevision:         1,
		ExpectedPointerVersion: 2,
		ExpectedControlVersion: &curCtrl,
		ViewerSegmentID:        s1.SegmentID,
	}); err != nil || rolled.ActivePresentationRev != 1 {
		t.Fatalf("RollbackPresentationRevision with matching control version: err=%v ptr=%+v", err, rolled)
	}
}

// Compile-time check that fakeACPFactory satisfies acpclient.SessionRunner factory signature.
var _ func() acpclient.SessionRunner = (*fakeACPFactory)(nil).New
