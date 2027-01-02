package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"dorothy/internal/model"
)

func TestWorkspaceStableIDAndSameNameIsolation(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dorothy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	base := t.TempDir()
	dirA := filepath.Join(base, "org-a", "dorothy")
	dirB := filepath.Join(base, "org-b", "dorothy")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	wsA, createdA, err := st.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: dirA})
	if err != nil || !createdA {
		t.Fatalf("resolve dirA: ws=%+v created=%v err=%v", wsA, createdA, err)
	}
	wsB, createdB, err := st.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: dirB})
	if err != nil || !createdB {
		t.Fatalf("resolve dirB: ws=%+v created=%v err=%v", wsB, createdB, err)
	}

	if wsA.ID == wsB.ID {
		t.Fatalf("same-name workspaces collided on ID %q", wsA.ID)
	}
	if wsA.Name != "dorothy" || wsB.Name != "dorothy" {
		t.Fatalf("unexpected display names: %q, %q", wsA.Name, wsB.Name)
	}
	if wsA.DefaultBranch == wsB.DefaultBranch {
		t.Fatalf("same-name workspaces collided on default branch %q", wsA.DefaultBranch)
	}

	// Re-resolving via a messy relative/uncleaned equivalent path returns the same stable ID.
	againA, createdAgain, err := st.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: filepath.Join(dirA, ".", "..", "dorothy"),
	})
	if err != nil || createdAgain || againA.ID != wsA.ID {
		t.Fatalf("re-resolve dirA: ws=%+v created=%v err=%v", againA, createdAgain, err)
	}
}

func TestWorktreeWriteLeaseD164AndV249Verification(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dorothy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	wsDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, _, err := st.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.SaveTask(model.ManagedTask{
		ID:        "task-001",
		Workspace: ws.ID,
		Title:     "Refactor bridge",
		Status:    "in_progress",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Segment 1 acquires write lease.
	ws, err = st.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID:  "seg-001",
		AttemptID:  "att-001",
		TaskID:     task.ID,
		ExecutorID: "exec-1",
	})
	if err != nil {
		t.Fatalf("AcquireWorktreeLease seg-001: %v", err)
	}

	// Demote seg-001 to background (D164): lease stays held and blocks seg-002 writes.
	ws, err = st.MarkWorktreeLeaseBackground(ws.ID, "seg-001", "master_preempted")
	if err != nil || ws.WriteLease == nil || !ws.WriteLease.Background {
		t.Fatalf("MarkWorktreeLeaseBackground: ws=%+v err=%v", ws, err)
	}
	if _, err := st.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{SegmentID: "seg-002"}); !errors.Is(err, ErrWorktreeLeaseConflict) {
		t.Fatalf("expected worktree lease conflict while background segment holds lease, got %v", err)
	}

	// Executor crashes unexpectedly (V2-49): transitions lease and bound task to needs_verification.
	ws, updatedTask, err := st.MarkWorktreeLeaseNeedsVerification(ws.ID, model.WorktreeLeaseExitRequest{
		SegmentID: "seg-001",
		Reason:    "process_killed",
	})
	if err != nil {
		t.Fatalf("MarkWorktreeLeaseNeedsVerification: %v", err)
	}
	if ws.WriteLease.Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected needs_verification lease status, got %q", ws.WriteLease.Status)
	}
	if updatedTask == nil || !updatedTask.NeedsVerification || updatedTask.Status != "needs_verification" {
		t.Fatalf("expected bound task marked needs_verification, got %+v", updatedTask)
	}

	// Neither silent release nor a new write lease is allowed before verification.
	if _, err := st.ReleaseWorktreeLease(ws.ID, "seg-001", "skip"); !errors.Is(err, ErrWorktreeLeaseConflict) {
		t.Fatalf("expected unverified release rejected, got %v", err)
	}
	if _, err := st.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{SegmentID: "seg-002"}); !errors.Is(err, ErrWorktreeLeaseConflict) {
		t.Fatalf("expected unverified acquire rejected, got %v", err)
	}

	// Explicit verification + release clears both lease and task flag.
	ws, verifiedTask, err := st.VerifyWorktreeLease(ws.ID, model.WorktreeLeaseVerifyRequest{
		VerifiedBy: "cli-2",
		Evidence:   "git status clean",
		Release:    true,
	})
	if err != nil {
		t.Fatalf("VerifyWorktreeLease: %v", err)
	}
	if ws.WriteLease.Status != model.WorktreeLeaseReleased {
		t.Fatalf("expected released lease, got %q", ws.WriteLease.Status)
	}
	if verifiedTask == nil || verifiedTask.NeedsVerification || verifiedTask.Status != "in_progress" {
		t.Fatalf("expected task restored after verify, got %+v", verifiedTask)
	}

	// Now seg-002 can safely acquire the lease.
	if _, err := st.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{SegmentID: "seg-002"}); err != nil {
		t.Fatalf("expected seg-002 acquire after verification, got %v", err)
	}
}

func TestTaskOptimisticVersionAndRequestLedgerAndPendingNotifications(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dorothy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.SaveTask(model.ManagedTask{ID: "task-v1", Workspace: "ws-001", Title: "Initial"})
	if err != nil {
		t.Fatal(err)
	}
	v1 := 1
	updated, err := st.UpdateTaskWithVersion(task.ID, &v1, "cli-1", func(tk *model.ManagedTask) error {
		tk.ProgressNote = "step 1"
		return nil
	})
	if err != nil || updated.Version != 2 {
		t.Fatalf("first update: task=%+v err=%v", updated, err)
	}

	// Stale expected_version=1 must fail with VersionConflictError carrying current version 2.
	_, err = st.UpdateTaskWithVersion(task.ID, &v1, "cli-2", func(tk *model.ManagedTask) error {
		tk.ProgressNote = "stale overwrite"
		return nil
	})
	var verErr *VersionConflictError
	if !errors.As(err, &verErr) || verErr.CurrentVersion != 2 || verErr.ExpectedVersion != 1 {
		t.Fatalf("expected VersionConflictError(1 vs 2), got %v", err)
	}

	// Request ledger rejects parameter mismatch on duplicate (client_id, request_id).
	rec1, err := st.SaveRequestLedger(model.RequestLedgerRecord{
		ClientID:     "cli-1",
		RequestID:    "req-42",
		Action:       "task.create",
		ParamsHash:   "hash-a",
		StatusCode:   201,
		ResponseJSON: json.RawMessage(`{"id":"task-v1"}`),
	})
	if err != nil || rec1.Key != "cli-1|req-42" {
		t.Fatalf("SaveRequestLedger: rec=%+v err=%v", rec1, err)
	}
	if _, err := st.SaveRequestLedger(model.RequestLedgerRecord{
		ClientID:     "cli-1",
		RequestID:    "req-42",
		Action:       "task.create",
		ParamsHash:   "hash-DIFFERENT",
		StatusCode:   201,
		ResponseJSON: json.RawMessage(`{"id":"task-v2"}`),
	}); !errors.Is(err, ErrRequestIDConflict) {
		t.Fatalf("expected ErrRequestIDConflict, got %v", err)
	}

	// Pending notifications count and explicit ack.
	n, err := st.AddPendingNotification(model.PendingNotification{
		Kind:        "reminder",
		RefID:       "r1",
		Text:        "Standup",
		PendingView: true,
		Delivered:   false,
		Reason:      "no_reachable_client",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cnt, err := st.PendingViewNotificationCount(); err != nil || cnt != 1 {
		t.Fatalf("PendingViewNotificationCount=%d err=%v, want 1", cnt, err)
	}
	acked, err := st.AckPendingNotification(n.ID, "cli-2")
	if err != nil || !acked.Acknowledged || acked.PendingView {
		t.Fatalf("AckPendingNotification: %+v err=%v", acked, err)
	}
	if cnt, err := st.PendingViewNotificationCount(); err != nil || cnt != 0 {
		t.Fatalf("PendingViewNotificationCount after ack=%d err=%v, want 0", cnt, err)
	}
}
