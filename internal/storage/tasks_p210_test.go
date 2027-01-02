package storage

import (
	"errors"
	"path/filepath"
	"testing"

	"dorothy/internal/model"
)

func TestP210_TaskAttemptsPendingOpsAndRestartPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dorothy.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	task, err := st.CreateTask(model.ManagedTask{
		ID:                 "task-p210-1",
		Kind:               model.TaskKindInternalFork,
		Workspace:          "ws-001",
		Title:              "Update settings page and open PR",
		AnchorMasterMsgID:  "msg-master-1",
		AcceptanceCriteria: []string{"tests pass", "PR created once"},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Allocate attempt 1 (epoch 1).
	task, att1, err := st.CreateTaskAttemptAtomic(task.ID, model.TaskAttempt{
		SegmentID:           "seg-001",
		BranchRef:           "task/t1-att-1",
		Harness:             "a-cli",
		Model:               "Neon",
		WorktreePath:        filepath.Join(t.TempDir(), "wt-1"),
		LoginEnvFingerprint: "fp-a",
	}, model.AttemptStatusSuperseded, nil, "dot")
	if err != nil {
		t.Fatalf("create attempt 1: %v", err)
	}
	if att1.AttemptNo != 1 || att1.Epoch != 1 || task.ActiveAttemptID != att1.ID || task.ActiveEpoch != 1 {
		t.Fatalf("unexpected attempt 1 state: task=%+v att=%+v", task, att1)
	}

	// Begin external PR write intent on attempt 1.
	task, att1, op, err := st.BeginTaskPendingOpAtomic(task.ID, att1.ID, model.PendingExternalOp{
		OpID:               "op-pr-1",
		Action:             "create_pr",
		TargetRef:          "repo:dorothy#feat-settings",
		Status:             model.PendingOpDispatchedUnverified,
		LocalProcessActive: true,
	}, "dot")
	if err != nil {
		t.Fatalf("begin pending op: %v", err)
	}
	if op.WriteIntentKey == "" {
		t.Fatalf("expected WriteIntentKey to be populated")
	}

	// Duplicate write for same (action, target) must be blocked!
	if _, _, _, dupErr := st.BeginTaskPendingOpAtomic(task.ID, att1.ID, model.PendingExternalOp{
		OpID:      "op-pr-2",
		Action:    "create_pr",
		TargetRef: "repo:dorothy#feat-settings",
	}, "dot"); !errors.Is(dupErr, ErrPendingOpUnverified) {
		t.Fatalf("expected ErrPendingOpUnverified on duplicate pending write, got %v", dupErr)
	}

	// Persist retry count and restart bbolt Store.
	task, _, err = st.UpdateTaskAndAttemptAtomic(task.ID, att1.ID, nil, "core", func(mt *model.ManagedTask, ma *model.TaskAttempt) error {
		ma.RetryCount = 2
		mt.CumulativeRetries = 2
		return nil
	})
	if err != nil {
		t.Fatalf("update retry count: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = st2.Close() }()

	reloadedTask, ok, err := st2.GetTask(task.ID)
	if err != nil || !ok {
		t.Fatalf("reload task: ok=%v err=%v", ok, err)
	}
	if reloadedTask.CumulativeRetries != 2 || len(reloadedTask.PendingOps) != 1 || reloadedTask.PendingOps[0].OpID != "op-pr-1" {
		t.Fatalf("expected retries & pending op to survive restart, got %+v", reloadedTask)
	}
	reloadedAtt, ok, err := st2.GetTaskAttempt(att1.ID)
	if err != nil || !ok || reloadedAtt.RetryCount != 2 {
		t.Fatalf("expected attempt retry count 2 after restart, got ok=%v err=%v att=%+v", ok, err, reloadedAtt)
	}

	// Verify intent survived in bucketIntents too.
	intentRec, okIntent, err := st2.GetWriteIntent(op.WriteIntentKey)
	if err != nil || !okIntent || intentRec.Status != model.WorkIntentDispatchedUnverified {
		t.Fatalf("expected dispatched_unverified write intent after restart, got ok=%v err=%v rec=%+v", okIntent, err, intentRec)
	}

	// Resolve pending op as verified_created with PR#101 -> reuses ref and confirms write intent.
	reloadedTask, _, resolvedOp, err := st2.ResolveTaskPendingOpAtomic(task.ID, "op-pr-1", nil, "core", func(p *model.PendingExternalOp, _ *model.ManagedTask, _ *model.TaskAttempt) error {
		p.Status = model.PendingOpVerifiedCreated
		p.ResultRef = "PR#101"
		p.LocalProcessActive = false
		p.LocalProcessStopped = true
		return nil
	})
	if err != nil {
		t.Fatalf("resolve pending op: %v", err)
	}
	if resolvedOp.ResultRef != "PR#101" || len(reloadedTask.ReusedArtifacts) != 1 || reloadedTask.ReusedArtifacts[0] != "PR#101" {
		t.Fatalf("expected PR#101 reused artifact, got task=%+v op=%+v", reloadedTask, resolvedOp)
	}
	intentRec, _, _ = st2.GetWriteIntent(op.WriteIntentKey)
	if intentRec.Status != model.WorkIntentConfirmed {
		t.Fatalf("expected write intent confirmed, got %s", intentRec.Status)
	}

	// Create attempt 2 -> supersedes attempt 1 and bumps ActiveEpoch to 2.
	task2, att2, err := st2.CreateTaskAttemptAtomic(task.ID, model.TaskAttempt{
		SegmentID:           "seg-002",
		ParentSegmentID:     "seg-001",
		Harness:             "b-cli",
		Model:               "Neon",
		WorktreePath:        filepath.Join(t.TempDir(), "wt-2"),
		LoginEnvFingerprint: "fp-b",
	}, model.AttemptStatusSealedTakeover, nil, "dot")
	if err != nil {
		t.Fatalf("create attempt 2: %v", err)
	}
	if att2.AttemptNo != 2 || att2.Epoch != 2 || task2.ActiveAttemptID != att2.ID || task2.ActiveEpoch != 2 {
		t.Fatalf("unexpected attempt 2: task=%+v att=%+v", task2, att2)
	}
	att1After, _, _ := st2.GetTaskAttempt(att1.ID)
	if att1After.Status != model.AttemptStatusSealedTakeover {
		t.Fatalf("expected attempt 1 sealed_takeover, got %s", att1After.Status)
	}

	// Stale op from attempt 1 must be rejected!
	if _, _, _, staleErr := st2.BeginTaskPendingOpAtomic(task.ID, att1.ID, model.PendingExternalOp{
		OpID:      "op-stale-1",
		Action:    "create_pr",
		TargetRef: "repo:dorothy#other",
	}, "stale"); !errors.Is(staleErr, ErrStaleAttemptEpoch) {
		t.Fatalf("expected ErrStaleAttemptEpoch from superseded attempt 1, got %v", staleErr)
	}

	// Record stale receipt strictly as audit without changing task status or active epoch.
	afterStale, err := st2.RecordStaleReceiptAtomic(task.ID, model.StaleReceiptRecord{
		AttemptID:      att1.ID,
		SegmentID:      "seg-001",
		Epoch:          1,
		Kind:           "completion",
		Status:         "completed",
		RejectedReason: "segment_sealed",
	})
	if err != nil {
		t.Fatalf("record stale receipt: %v", err)
	}
	if afterStale.Status != "in_progress" || afterStale.ActiveEpoch != 2 || len(afterStale.StaleReceipts) != 1 {
		t.Fatalf("stale receipt must not mutate task status/epoch, got %+v", afterStale)
	}
}

func TestP210_ExternalTaskRefIsolationA42VsB42(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dorothy.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	taskA, err := st.CreateTask(model.ManagedTask{
		ID:    "task-ext-a",
		Kind:  model.TaskKindExternalWorkflow,
		Title: "Tool A review 42",
		ExternalRef: &model.ExternalTaskRef{
			Connection: "A",
			RemoteID:   "42",
			DisplayRef: "A/42",
		},
	})
	if err != nil {
		t.Fatalf("create task A/42: %v", err)
	}
	taskB, err := st.CreateTask(model.ManagedTask{
		ID:    "task-ext-b",
		Kind:  model.TaskKindExternalWorkflow,
		Title: "Tool B review 42",
		ExternalRef: &model.ExternalTaskRef{
			Connection: "B",
			RemoteID:   "42",
			DisplayRef: "B/42",
		},
	})
	if err != nil {
		t.Fatalf("create task B/42: %v", err)
	}

	foundA, okA, err := st.FindTaskByExternalRef("A", "42")
	if err != nil || !okA || foundA.ID != taskA.ID {
		t.Fatalf("expected A/42 -> %s, got ok=%v err=%v task=%+v", taskA.ID, okA, err, foundA)
	}
	foundB, okB, err := st.FindTaskByExternalRef("B", "42")
	if err != nil || !okB || foundB.ID != taskB.ID {
		t.Fatalf("expected B/42 -> %s, got ok=%v err=%v task=%+v", taskB.ID, okB, err, foundB)
	}
}
