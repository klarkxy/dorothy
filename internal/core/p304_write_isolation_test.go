package core

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func initP304TempGitRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	repoDir := t.TempDir()
	runGitMust(t, repoDir, "init", "-b", "main")
	runGitMust(t, repoDir, "config", "user.name", "Dorothy Test")
	runGitMust(t, repoDir, "config", "user.email", "dorothy-test@example.com")
	runGitMust(t, repoDir, "config", "core.autocrlf", "false")

	for rel, content := range files {
		abs := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGitMust(t, repoDir, "add", "-A")
	runGitMust(t, repoDir, "commit", "-m", "initial commit")
	head := strings.TrimSpace(runGitMust(t, repoDir, "rev-parse", "HEAD"))
	return repoDir, head
}

func runGitMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return string(out)
}

func startP304TestEngine(t *testing.T, dataDir string, spec *p301MockDriverSpec) *Engine {
	t.Helper()
	if dataDir == "" {
		dataDir = t.TempDir()
	}
	var newClient func() acpclient.SessionRunner
	if spec != nil {
		newClient = spec.newRunner
	} else {
		defaultSpec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-p304"}
		newClient = defaultSpec.newRunner
	}
	eng, err := NewEngine(EngineOptions{
		Config: model.AppConfig{
			DataDir:      dataDir,
			WorkspaceDir: filepath.Join(dataDir, "workspace"),
			Harness: model.HarnessConfig{
				Kind:  model.HarnessClaude,
				Model: "claude-sonnet-4",
			},
		},
		NewACPClient: newClient,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

// TestP304_V304_ConcurrentGitWorktreeIsolationAndConflictVisibility verifies the
// primary V3-04 acceptance criteria:
//   - Master keeps uncommitted changes (both modified tracked file and untracked draft) in main repo.
//   - Two delegated tasks concurrently modify the SAME file inside isolated Dorothy-owned git worktrees.
//   - Each task's unified diff, test evidence, and artifact bundle are independently viewable & persisted.
//   - Read-only 3-way merge conflict analysis surfaces exact conflict markers without touching master's tree.
//   - Master's uncommitted files remain byte-for-byte identical throughout edits, diffs, conflict checks, and cleanup.
func TestP304_V304_ConcurrentGitWorktreeIsolationAndConflictVisibility(t *testing.T) {
	ctx := context.Background()
	repoDir, baseCommit := initP304TempGitRepo(t, map[string]string{
		"settings.go": "package settings\n\nconst DefaultModel = \"base-model\"\nconst TimeoutSec = 30\n",
		"readme.md":   "line1: title\nline2: body\nline3: footer\n",
	})

	// Master creates uncommitted modifications and an untracked draft in the main working copy.
	masterSettingsPath := filepath.Join(repoDir, "settings.go")
	masterSettingsDraft := "package settings\n\n// MASTER UNCOMMITTED DRAFT - DO NOT OVERWRITE\nconst DefaultModel = \"master-wip\"\nconst TimeoutSec = 30\n"
	if err := os.WriteFile(masterSettingsPath, []byte(masterSettingsDraft), 0o644); err != nil {
		t.Fatalf("write master settings draft: %v", err)
	}
	masterNotesPath := filepath.Join(repoDir, "master_notes.md")
	masterNotesDraft := "# Master Private WIP Notes\nkeep this untouched byte-for-byte\n"
	if err := os.WriteFile(masterNotesPath, []byte(masterNotesDraft), 0o644); err != nil {
		t.Fatalf("write master notes draft: %v", err)
	}
	_, masterSettingsHashBefore, _, _ := hashFile(masterSettingsPath)
	_, masterNotesHashBefore, _, _ := hashFile(masterNotesPath)

	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-v304",
	}
	eng := startP304TestEngine(t, "", spec)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	// Seed a master anchor message on main.
	if _, execErr := eng.SendSegmentMessage(ctx, masterCaller, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "修一下设置页默认模型和保存失败，给我看各自差异，先别提交。",
	}); execErr != nil {
		t.Fatalf("seed main message: %v", execErr)
	}

	// Delegate Task A & Task B concurrently against the SAME Git repository.
	delA, errA := eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			Title:        "Task A: settings UI model selector",
			WorkspaceDir: repoDir,
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
		},
	})
	if errA != nil || !delA.Delegation.Delegated {
		t.Fatalf("delegate Task A failed: err=%v res=%+v", errA, delA)
	}
	delB, errB := eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			Title:        "Task B: config save fix",
			WorkspaceDir: repoDir,
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
		},
	})
	if errB != nil || !delB.Delegation.Delegated {
		t.Fatalf("delegate Task B failed: err=%v res=%+v", errB, delB)
	}

	leaseA := delA.WorkCopy.Lease
	leaseB := delB.WorkCopy.Lease

	// Both tasks must share the logical WorkspaceID, use distinct Dorothy-owned worktrees at baseCommit,
	// keep unified AttemptIDs across Registration/DriverSlot/Grant/WorkCopyLease, and record master's
	// pre-existing uncommitted dirty files.
	if delA.WorkCopy.WorkspaceID != delB.WorkCopy.WorkspaceID {
		t.Fatalf("expected same logical WorkspaceID, got %q vs %q", delA.WorkCopy.WorkspaceID, delB.WorkCopy.WorkspaceID)
	}
	if delA.Delegation.Registration.AttemptID == "" ||
		delA.Delegation.Registration.AttemptID != delA.Delegation.Registration.DriverSlot.AttemptID ||
		delA.Delegation.Registration.AttemptID != leaseA.AttemptID {
		t.Fatalf("expected unified AttemptID across delegation/slot/lease, got reg=%q slot=%q lease=%q",
			delA.Delegation.Registration.AttemptID, delA.Delegation.Registration.DriverSlot.AttemptID, leaseA.AttemptID)
	}
	if delA.Delegation.Attempt == nil || delA.Delegation.Attempt.WorktreeLeaseID != leaseA.LeaseID {
		t.Fatalf("expected TaskAttempt.WorktreeLeaseID=%q, got %+v", leaseA.LeaseID, delA.Delegation.Attempt)
	}
	// Restricted caller passing valid wsA + out-of-scope source dir MUST be rejected with 403 before creating any worktree.
	otherRepoDir, _ := initP304TempGitRepo(t, map[string]string{"secret.txt": "private\n"})
	restrictedCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		SegmentID: delA.Delegation.Registration.SegmentID,
		Scope: model.SegmentScope{
			Role:            model.SegmentRoleTask,
			AllowedProjects: []string{delA.WorkCopy.WorkspaceID},
			AllowFork:       true,
		},
	}
	beforeLeases, _ := eng.ListWorkCopyLeases("", "")
	if _, escErr := eng.DelegateTaskWithIsolatedWorkCopy(ctx, restrictedCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			ParentSegmentID: delA.Delegation.Registration.SegmentID,
			Title:           "Escaping worktree attempt",
			WorkspaceID:     delA.WorkCopy.WorkspaceID,
			WorkspaceDir:    otherRepoDir,
		},
	}); escErr == nil || escErr.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for restricted caller escaping root, got %+v", escErr)
	}
	afterLeases, _ := eng.ListWorkCopyLeases("", "")
	if len(afterLeases) != len(beforeLeases) {
		t.Fatalf("rejected out-of-scope delegation must not create workcopy leases (%d -> %d)", len(beforeLeases), len(afterLeases))
	}
	if leaseA.IsolationMode != model.WorkCopyModeGitWorktree || leaseB.IsolationMode != model.WorkCopyModeGitWorktree {
		t.Fatalf("expected git_worktree isolation, got %q and %q", leaseA.IsolationMode, leaseB.IsolationMode)
	}
	if !leaseA.DorothyOwned || !leaseB.DorothyOwned {
		t.Fatalf("expected DorothyOwned=true for isolated worktrees")
	}
	if leaseA.WorkCopyPath == leaseB.WorkCopyPath || leaseA.WorkCopyPath == leaseA.SourceRootPath {
		t.Fatalf("expected distinct isolated worktree dirs, got A=%q B=%q src=%q", leaseA.WorkCopyPath, leaseB.WorkCopyPath, leaseA.SourceRootPath)
	}
	if leaseA.BaseCommit != baseCommit || leaseB.BaseCommit != baseCommit {
		t.Fatalf("expected base commit %s, got A=%s B=%s", baseCommit, leaseA.BaseCommit, leaseB.BaseCommit)
	}
	if len(leaseA.PreExistingDirtyFiles) != 2 {
		t.Fatalf("expected 2 pre-existing master dirty files recorded, got %+v", leaseA.PreExistingDirtyFiles)
	}
	if delA.WorkCopy.Boundary.ExternalShellSandboxed || !delA.WorkCopy.Boundary.ManagedPathsEnforced {
		t.Fatalf("unexpected D158 boundary report: %+v", delA.WorkCopy.Boundary)
	}

	// Both tasks concurrently edit the SAME lines of settings.go (conflicting), non-overlapping lines
	// of readme.md (auto-mergeable), plus untracked files & binary artifact.
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseA.LeaseID,
		SegmentID:  leaseA.SegmentID,
		AttemptID:  leaseA.AttemptID,
		TargetPath: "settings.go",
		Content:    []byte("package settings\n\nconst DefaultModel = \"task-a-ui-model\"\nconst TimeoutSec = 30\n"),
	}); wErr != nil {
		t.Fatalf("Task A write settings.go: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseA.LeaseID,
		SegmentID:  leaseA.SegmentID,
		AttemptID:  leaseA.AttemptID,
		TargetPath: "readme.md",
		Content:    []byte("line1: title updated by A\nline2: body\nline3: footer\n"),
	}); wErr != nil {
		t.Fatalf("Task A write readme.md: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseA.LeaseID,
		SegmentID:  leaseA.SegmentID,
		AttemptID:  leaseA.AttemptID,
		TargetPath: "ui_panel.go",
		Content:    []byte("package settings\n\nfunc RenderModelPicker() string { return \"picker\" }\n"),
	}); wErr != nil {
		t.Fatalf("Task A write untracked ui_panel.go: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseA.LeaseID,
		SegmentID:  leaseA.SegmentID,
		AttemptID:  leaseA.AttemptID,
		TargetPath: "icon.bin",
		Content:    []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02},
	}); wErr != nil {
		t.Fatalf("Task A write binary icon.bin: %v", wErr)
	}

	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseB.LeaseID,
		SegmentID:  leaseB.SegmentID,
		AttemptID:  leaseB.AttemptID,
		TargetPath: "settings.go",
		Content:    []byte("package settings\n\nconst DefaultModel = \"task-b-config-model\"\nconst TimeoutSec = 45\n"),
	}); wErr != nil {
		t.Fatalf("Task B write settings.go: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseB.LeaseID,
		SegmentID:  leaseB.SegmentID,
		AttemptID:  leaseB.AttemptID,
		TargetPath: "readme.md",
		Content:    []byte("line1: title\nline2: body\nline3: footer updated by B\n"),
	}); wErr != nil {
		t.Fatalf("Task B write readme.md: %v", wErr)
	}

	// Submit results & archive immutable artifact bundles for both tasks.
	artA, sErrA := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   leaseA.LeaseID,
		SegmentID: leaseA.SegmentID,
		AttemptID: leaseA.AttemptID,
		Summary:   "Task A updated settings model selector",
		TestEvidence: []model.WorkCopyTestEvidence{{
			Command:  "go test ./settings/...",
			Passed:   true,
			ExitCode: 0,
			Summary:  "all 4 UI tests passed",
		}},
	})
	if sErrA != nil {
		t.Fatalf("SubmitWorkCopyResult A: %v", sErrA)
	}
	artB, sErrB := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   leaseB.LeaseID,
		SegmentID: leaseB.SegmentID,
		AttemptID: leaseB.AttemptID,
		Summary:   "Task B fixed settings persistence",
		TestEvidence: []model.WorkCopyTestEvidence{{
			Command:  "go test ./config/...",
			Passed:   true,
			ExitCode: 0,
			Summary:  "save path verified",
		}},
	})
	if sErrB != nil {
		t.Fatalf("SubmitWorkCopyResult B: %v", sErrB)
	}

	// Verify independent diffs, binary summary, archive files, and task/attempt binding.
	if !strings.Contains(artA.UnifiedDiff, "task-a-ui-model") || strings.Contains(artA.UnifiedDiff, "task-b-config-model") {
		t.Fatalf("Task A diff should isolate only Task A changes, got:\n%s", artA.UnifiedDiff)
	}
	if !strings.Contains(artA.UnifiedDiff, "RenderModelPicker") {
		t.Fatalf("Task A diff should include untracked text file diff, got:\n%s", artA.UnifiedDiff)
	}
	if !strings.Contains(artB.UnifiedDiff, "task-b-config-model") || strings.Contains(artB.UnifiedDiff, "task-a-ui-model") {
		t.Fatalf("Task B diff should isolate only Task B changes, got:\n%s", artB.UnifiedDiff)
	}
	if !artA.MasterDraftIntact || !artB.MasterDraftIntact {
		t.Fatalf("expected MasterDraftIntact=true on both bundles, got A=%v B=%v", artA.MasterDraftIntact, artB.MasterDraftIntact)
	}
	var sawBinary bool
	for _, ch := range artA.ChangedFiles {
		if ch.Path == "icon.bin" && ch.IsBinary && ch.SHA256 != "" {
			sawBinary = true
		}
	}
	if !sawBinary {
		t.Fatalf("expected binary file SHA-256 summary for icon.bin, got %+v", artA.ChangedFiles)
	}
	for _, path := range []string{artA.ManifestPath, artA.PatchPath, artA.TestEvidencePath, artB.ManifestPath, artB.PatchPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected archived artifact file %q to exist: %v", path, err)
		}
	}
	taskA, okTA, _ := eng.store.GetTask(leaseA.TaskID)
	if !okTA || !slices.Contains(taskA.ReusedArtifacts, artA.ArtifactRef) {
		t.Fatalf("expected task A ReusedArtifacts to contain %q, got %+v", artA.ArtifactRef, taskA.ReusedArtifacts)
	}

	// Read-only 3-way conflict detection between Task A and Task B.
	conflictRep, cErr := eng.DetectWorkCopyConflicts(ctx, DetectConflictsRequest{
		LeftLeaseID:  leaseA.LeaseID,
		RightLeaseID: leaseB.LeaseID,
		LeftLabel:    "task-A",
		RightLabel:   "task-B",
	})
	if cErr != nil {
		t.Fatalf("DetectWorkCopyConflicts: %v", cErr)
	}
	if !conflictRep.HasConflicts || !conflictRep.ReadOnlyAnalysis || !conflictRep.MasterDraftIntact {
		t.Fatalf("expected read-only conflict report with intact master draft, got %+v", conflictRep)
	}
	if len(conflictRep.Conflicts) != 1 || conflictRep.Conflicts[0].Path != "settings.go" || conflictRep.Conflicts[0].Kind != "content_conflict" {
		t.Fatalf("expected 1 content_conflict on settings.go, got %+v", conflictRep.Conflicts)
	}
	markers := conflictRep.Conflicts[0].ConflictMarkers
	if !strings.Contains(markers, "<<<<<<<") || !strings.Contains(markers, "=======") || !strings.Contains(markers, ">>>>>>>") ||
		!strings.Contains(markers, "task-a-ui-model") || !strings.Contains(markers, "task-b-config-model") {
		t.Fatalf("expected clear 3-way conflict markers containing both sides, got:\n%s", markers)
	}
	if !slices.Contains(conflictRep.CleanAutoMerged, "readme.md") {
		t.Fatalf("expected non-overlapping readme.md edits in CleanAutoMerged, got %+v", conflictRep.CleanAutoMerged)
	}
	if !slices.Contains(conflictRep.MasterDirtyOverlaps, "settings.go") {
		t.Fatalf("expected MasterDirtyOverlaps to flag settings.go, got %+v", conflictRep.MasterDirtyOverlaps)
	}

	// Release leases and safely clean up Dorothy-owned temporary worktrees (artifacts already archived).
	if _, rErr := eng.ReleaseWorkCopyLease(leaseA.LeaseID, leaseA.SegmentID, "submitted"); rErr != nil {
		t.Fatalf("release A: %v", rErr)
	}
	if _, rErr := eng.ReleaseWorkCopyLease(leaseB.LeaseID, leaseB.SegmentID, "submitted"); rErr != nil {
		t.Fatalf("release B: %v", rErr)
	}
	cleanA, clErrA := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: leaseA.LeaseID})
	if clErrA != nil || !cleanA.Cleaned {
		t.Fatalf("cleanup A failed: err=%v res=%+v", clErrA, cleanA)
	}
	cleanB, clErrB := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: leaseB.LeaseID})
	if clErrB != nil || !cleanB.Cleaned {
		t.Fatalf("cleanup B failed: err=%v res=%+v", clErrB, cleanB)
	}
	if _, err := os.Stat(leaseA.WorkCopyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktree A %q to be removed", leaseA.WorkCopyPath)
	}

	// Cryptographically prove master's uncommitted files in the main repo remained 100% unchanged!
	_, masterSettingsHashAfter, existsSettings, _ := hashFile(masterSettingsPath)
	_, masterNotesHashAfter, existsNotes, _ := hashFile(masterNotesPath)
	if !existsSettings || masterSettingsHashAfter != masterSettingsHashBefore {
		t.Fatalf("master uncommitted settings.go was altered! before=%s after=%s", masterSettingsHashBefore, masterSettingsHashAfter)
	}
	if !existsNotes || masterNotesHashAfter != masterNotesHashBefore {
		t.Fatalf("master untracked master_notes.md was altered! before=%s after=%s", masterNotesHashBefore, masterNotesHashAfter)
	}
	// Offline archived diffs remain readable even after temporary worktrees were cleaned up.
	savedArtA, okArtA, _ := eng.GetWorkCopyArtifact(artA.ArtifactID)
	if !okArtA || !strings.Contains(savedArtA.UnifiedDiff, "task-a-ui-model") {
		t.Fatalf("expected archived artifact A to remain readable after worktree cleanup")
	}
}

// TestP304_PassiveBackgroundWriteLeaseRule_D163 verifies D163/D147/D164:
//   - Foreground segment S1 acquires a direct working-copy lease and enters TurnPhaseConstructing.
//   - Master interrupts S1 -> S1 is passively demoted to background and RETAINS its write lease.
//   - New foreground segment S2 is BLOCKED from concurrently writing the same working copy
//     with passive_background_lease_held until S1 releases its lease OR S2 binds a fresh worktree.
//   - Soft steer on S1 prevents premature artifact submission / lease release until consumed.
func TestP304_PassiveBackgroundWriteLeaseRule_D163(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	})

	eng := startP304TestEngine(t, "", nil)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}

	// Foreground S1 claims direct exclusive write lease on the project working copy.
	prepS1, pErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID:     mainNode.SegmentID,
		SourceDir:     repoDir,
		DirectInPlace: true,
		Reason:        "foreground_construction",
	})
	if pErr != nil {
		t.Fatalf("PrepareWorkCopy S1: %v", pErr)
	}
	leaseS1 := prepS1.Lease

	// Mark S1 actively constructing (simulating mid-tool execution) and trigger master interruption.
	slotS1 := eng.getOrCreateSlot(mainNode.SegmentID)
	slotS1.stateMu.Lock()
	slotS1.inFlight = true
	slotS1.turnPhase = model.TurnPhaseConstructing
	slotS1.stateMu.Unlock()

	msgResp, mErr := eng.SendSegmentMessage(ctx, masterCaller, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "先等等，帮我顺便查下另一个问题！",
	})
	if mErr != nil {
		t.Fatalf("SendSegmentMessage preempt: %v", mErr)
	}
	if !msgResp.Preempted || msgResp.DemotedSegmentID != mainNode.SegmentID || msgResp.NewForegroundSegmentID == "" {
		t.Fatalf("expected passive preemptive fork, got %+v", msgResp)
	}
	segS2 := msgResp.NewForegroundSegmentID

	// Clear simulated in-flight flag on S1 after preemption.
	slotS1.stateMu.Lock()
	slotS1.inFlight = false
	slotS1.turnPhase = model.TurnPhaseIdle
	slotS1.stateMu.Unlock()

	// Verify S1 retained its lease as a background construction segment.
	refreshedS1, okS1, _ := eng.GetWorkCopyLease(leaseS1.LeaseID)
	if !okS1 || refreshedS1.Status != model.WorktreeLeaseActive || !refreshedS1.Background {
		t.Fatalf("expected S1 lease active & background=true after preemption, got %+v", refreshedS1)
	}

	// S1 can still perform managed writes on its working copy.
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    leaseS1.LeaseID,
		SegmentID:  mainNode.SegmentID,
		TargetPath: "main.go",
		Content:    []byte("package main\n\n// updated by passively demoted S1\nfunc main() {}\n"),
	}); wErr != nil {
		t.Fatalf("demoted S1 should keep write access to its own working copy: %v", wErr)
	}

	// New foreground S2 MUST be blocked from concurrently writing the same working copy in place.
	_, s2DirectErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID:     segS2,
		SourceDir:     repoDir,
		DirectInPlace: true,
	})
	if s2DirectErr == nil || s2DirectErr.Code != "passive_background_lease_held" {
		t.Fatalf("expected passive_background_lease_held for S2 direct write, got %+v", s2DirectErr)
	}

	// S2 MUST also be blocked if it tries to use S1's lease directly.
	if _, _, hijackErr := eng.AssertManagedWriteAllowed(leaseS1.LeaseID, segS2, "", "main.go"); hijackErr == nil || hijackErr.Code != "workcopy_lease_held" {
		t.Fatalf("expected workcopy_lease_held when S2 tries S1's lease, got %+v", hijackErr)
	}

	// S2 CAN bind a fresh isolated Git worktree without conflicting with S1's working copy!
	prepS2Isolated, s2IsoErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID:     segS2,
		SourceDir:     repoDir,
		DirectInPlace: false,
	})
	if s2IsoErr != nil || !prepS2Isolated.CreatedIsolatedCopy || prepS2Isolated.Lease.WorkCopyPath == leaseS1.WorkCopyPath {
		t.Fatalf("expected S2 to bind fresh isolated git worktree, got err=%v res=%+v", s2IsoErr, prepS2Isolated)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    prepS2Isolated.Lease.LeaseID,
		SegmentID:  segS2,
		TargetPath: "main.go",
		Content:    []byte("package main\n\n// isolated S2 change\nfunc main() {}\n"),
	}); wErr != nil {
		t.Fatalf("S2 write in isolated worktree failed: %v", wErr)
	}

	// D164 steer fence: enqueue soft steer on S1 -> blocks premature submit & lease release until consumed.
	if _, stErr := eng.SteerSegment(ctx, masterCaller, model.SegmentSteerRequest{
		TargetSegmentID: mainNode.SegmentID,
		Text:            "顺便把边界注释补齐再收尾",
	}); stErr != nil {
		t.Fatalf("SteerSegment S1: %v", stErr)
	}
	if _, subErr := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   leaseS1.LeaseID,
		SegmentID: mainNode.SegmentID,
	}); subErr == nil || subErr.Code != "pending_steers_unconsumed" {
		t.Fatalf("expected pending_steers_unconsumed on SubmitWorkCopyResult while steer pending, got %+v", subErr)
	}
	if _, relErr := eng.ReleaseWorkCopyLease(leaseS1.LeaseID, mainNode.SegmentID, "done"); relErr == nil || relErr.Code != "pending_steers_unconsumed" {
		t.Fatalf("expected pending_steers_unconsumed on ReleaseWorkCopyLease while steer pending, got %+v", relErr)
	}

	// Consume steer on S1 -> S1 submits, releases lease -> S2 can now acquire direct lease on original copy!
	if _, _, cErr := eng.ConsumeSegmentSteers(mainNode.SegmentID); cErr != nil {
		t.Fatalf("ConsumeSegmentSteers: %v", cErr)
	}
	if _, subErr := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   leaseS1.LeaseID,
		SegmentID: mainNode.SegmentID,
		Summary:   "S1 finished after steer",
	}); subErr != nil {
		t.Fatalf("SubmitWorkCopyResult after steer consumed: %v", subErr)
	}
	if _, relErr := eng.ReleaseWorkCopyLease(leaseS1.LeaseID, mainNode.SegmentID, "sealed_and_merged"); relErr != nil {
		t.Fatalf("ReleaseWorkCopyLease S1: %v", relErr)
	}
	prepS2AfterRelease, afterErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID:     segS2,
		SourceDir:     repoDir,
		DirectInPlace: true,
	})
	if afterErr != nil || prepS2AfterRelease.Lease.Status != model.WorktreeLeaseActive {
		t.Fatalf("expected S2 direct lease to succeed after S1 release, got err=%v res=%+v", afterErr, prepS2AfterRelease)
	}
}

// TestP304_NonGitSerializedAndIsolatedDir verifies D147 non-Git isolation:
//   - Serializes overlapping target paths & blocks when non-interference cannot be proven.
//   - Allows provably disjoint target files while enforcing scope & path traversal guards.
//   - Supports isolated copy directory mode (<data-dir>/workcopies/) with real unified diff & safe cleanup.
func TestP304_NonGitSerializedAndIsolatedDir(t *testing.T) {
	ctx := context.Background()
	nonGitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonGitDir, "a.txt"), []byte("alpha v1\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonGitDir, "b.txt"), []byte("beta v1\n"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}

	eng := startP304TestEngine(t, "", nil)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	// 1. Task 1 acquires serialized lease on a.txt.
	p1, err1 := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:          "task-ng-1",
		SegmentID:       "seg-ng-1",
		SourceDir:       nonGitDir,
		WritableTargets: []string{"a.txt"},
	})
	if err1 != nil || p1.Lease.IsGitRepo || p1.Lease.IsolationMode != model.WorkCopyModeNonGitSerialized {
		t.Fatalf("expected non_git_serialized lease, got err=%v res=%+v", err1, p1)
	}

	// 2. Overlapping target (a.txt) MUST be blocked.
	if _, errOverlap := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:          "task-ng-2",
		SegmentID:       "seg-ng-2",
		SourceDir:       nonGitDir,
		WritableTargets: []string{"a.txt"},
	}); errOverlap == nil || errOverlap.Code != "write_isolation_unproven" {
		t.Fatalf("expected write_isolation_unproven for overlapping non-git target, got %+v", errOverlap)
	}

	// 3. Whole-directory target (".") cannot prove non-interference -> MUST be blocked.
	if _, errWhole := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-ng-3",
		SegmentID: "seg-ng-3",
		SourceDir: nonGitDir,
	}); errWhole == nil || errWhole.Code != "write_isolation_unproven" {
		t.Fatalf("expected write_isolation_unproven for whole-dir non-git overlap, got %+v", errWhole)
	}

	// 4. Provably disjoint target (b.txt) succeeds, while cross-target & traversal writes are forbidden.
	p2, err2 := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:          "task-ng-4",
		SegmentID:       "seg-ng-4",
		SourceDir:       nonGitDir,
		WritableTargets: []string{"b.txt"},
	})
	if err2 != nil {
		t.Fatalf("expected disjoint non-git target b.txt to succeed: %v", err2)
	}
	if _, scopeErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    p1.Lease.LeaseID,
		SegmentID:  "seg-ng-1",
		TargetPath: "b.txt",
		Content:    []byte("forbidden cross write"),
	}); scopeErr == nil || scopeErr.Code != "target_out_of_scope" {
		t.Fatalf("expected target_out_of_scope when writing outside WritableTargets, got %+v", scopeErr)
	}
	if _, escErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    p1.Lease.LeaseID,
		SegmentID:  "seg-ng-1",
		TargetPath: "../escaped.txt",
		Content:    []byte("traversal"),
	}); escErr == nil || escErr.Code != "target_out_of_scope" {
		t.Fatalf("expected target_out_of_scope on path traversal, got %+v", escErr)
	}

	// Release p1 & p2.
	if _, rErr := eng.ReleaseWorkCopyLease(p1.Lease.LeaseID, "seg-ng-1", "done"); rErr != nil {
		t.Fatalf("release p1: %v", rErr)
	}
	if _, rErr := eng.ReleaseWorkCopyLease(p2.Lease.LeaseID, "seg-ng-4", "done"); rErr != nil {
		t.Fatalf("release p2: %v", rErr)
	}

	// 5. Non-Git isolated copy directory mode preserves original directory untouched.
	pIso, errIso := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:                     "task-ng-iso",
		SegmentID:                  "seg-ng-iso",
		SourceDir:                  nonGitDir,
		PreferIsolatedDirForNonGit: true,
	})
	if errIso != nil || pIso.Lease.IsolationMode != model.WorkCopyModeNonGitIsolatedDir || !pIso.Lease.DorothyOwned {
		t.Fatalf("expected non_git_isolated_dir, got err=%v res=%+v", errIso, pIso)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    pIso.Lease.LeaseID,
		SegmentID:  "seg-ng-iso",
		TargetPath: "a.txt",
		Content:    []byte("alpha v2 in isolated copy\n"),
	}); wErr != nil {
		t.Fatalf("write isolated non-git copy: %v", wErr)
	}
	origBytes, _ := os.ReadFile(filepath.Join(nonGitDir, "a.txt"))
	if string(origBytes) != "alpha v1\n" {
		t.Fatalf("original non-git file was mutated: %q", string(origBytes))
	}
	artIso, subErr := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   pIso.Lease.LeaseID,
		SegmentID: "seg-ng-iso",
		Summary:   "non-git isolated edit",
	})
	if subErr != nil {
		t.Fatalf("submit non-git isolated artifact: %v", subErr)
	}
	if !strings.Contains(artIso.UnifiedDiff, "alpha v2 in isolated copy") {
		t.Fatalf("expected unified diff for isolated non-git edit, got:\n%s", artIso.UnifiedDiff)
	}
	if _, rErr := eng.ReleaseWorkCopyLease(pIso.Lease.LeaseID, "seg-ng-iso", "done"); rErr != nil {
		t.Fatalf("release isolated copy: %v", rErr)
	}
	clRes, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pIso.Lease.LeaseID})
	if clErr != nil || !clRes.Cleaned {
		t.Fatalf("cleanup isolated copy failed: err=%v res=%+v", clErr, clRes)
	}
	if _, statErr := os.Stat(nonGitDir); statErr != nil {
		t.Fatalf("source non-git directory must remain intact after cleanup: %v", statErr)
	}
}

// TestP304_EdgeCases_MissingDir_LostProcess_BranchHeadMoved_RestartPersistence
// exercises all required V3-04 edge cases:
//   - Missing directory on bind and mid-flight worktree deletion.
//   - Lost executor process -> needs_verification surviving Core restart and blocking re-entry.
//   - Branch head movement in source repo & master edits detected by ReverifyWorkCopy and read-only conflict check.
func TestP304_EdgeCases_MissingDir_LostProcess_BranchHeadMoved_RestartPersistence(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	eng := startP304TestEngine(t, dataDir, nil)

	// Edge Case 1: Missing source directory fails cleanly without creating it.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, errMiss := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID: "seg-missing",
		SourceDir: missingDir,
	}); errMiss == nil || errMiss.Code != "directory_missing" {
		t.Fatalf("expected directory_missing, got %+v", errMiss)
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source dir should not have been created")
	}

	// Edge Case 2: Lost process / stale lease persists needs_verification across Engine restart.
	nonGitDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(nonGitDir, "doc.txt"), []byte("v1\n"), 0o644)
	taskRec, tErr := eng.store.CreateTask(model.ManagedTask{
		ID:     "task-lost-proc",
		Title:  "Lost process test",
		Status: "in_progress",
	})
	if tErr != nil {
		t.Fatalf("create task: %v", tErr)
	}
	pLost, errLost := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:      taskRec.ID,
		SegmentID:   "seg-lost-1",
		SourceDir:   nonGitDir,
		ExecutorPID: 999999,
	})
	if errLost != nil {
		t.Fatalf("prepare lost-process lease: %v", errLost)
	}

	revLost, rErr := eng.ReverifyWorkCopy(ctx, ReverifyWorkCopyRequest{
		LeaseID:             pLost.Lease.LeaseID,
		Trigger:             "executor_lost",
		ProcessAliveChecker: func(pid int) bool { return false },
	})
	if rErr != nil || !revLost.ExecutorProcessMissing || !revLost.NeedsVerification || revLost.Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected ExecutorProcessMissing + needs_verification, got err=%v rep=%+v", rErr, revLost)
	}

	// Restart Core Engine against the SAME DataDir and verify stale unverified lease still blocks writes!
	if err := eng.Close(); err != nil {
		t.Fatalf("close engine for restart: %v", err)
	}
	eng2 := startP304TestEngine(t, dataDir, nil)

	if _, blockErr := eng2.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID: "seg-new-writer",
		SourceDir: nonGitDir,
	}); blockErr == nil || blockErr.Code != "workcopy_lease_unverified" {
		t.Fatalf("expected workcopy_lease_unverified after restart, got %+v", blockErr)
	}
	if _, relErr := eng2.ReleaseWorkCopyLease(pLost.Lease.LeaseID, "seg-lost-1", "skip"); relErr == nil || relErr.Code != "workcopy_lease_unverified" {
		t.Fatalf("expected unverified lease release to be blocked, got %+v", relErr)
	}

	// Explicitly verify & release -> clears needs_verification on lease and task, unblocking new writers.
	resolvedLease, resolvedTask, vErr := eng2.ResolveWorkCopyVerification(pLost.Lease.LeaseID, "master", "checked disk state; safe to release", true)
	if vErr != nil || resolvedLease.Status != model.WorktreeLeaseReleased || resolvedTask == nil || resolvedTask.NeedsVerification {
		t.Fatalf("expected verification resolution to clear needs_verification, got err=%v lease=%+v task=%+v", vErr, resolvedLease, resolvedTask)
	}
	if _, okAfterErr := eng2.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID: "seg-new-writer",
		SourceDir: nonGitDir,
	}); okAfterErr != nil {
		t.Fatalf("expected new writer to succeed after verification release: %v", okAfterErr)
	}

	// Edge Case 3: Branch head movement, master edit re-check, and mid-flight worktree directory loss.
	repoDir, baseCommit := initP304TempGitRepo(t, map[string]string{
		"app.go": "package app\n\nconst Version = 1\n",
	})
	pGit, gErr := eng2.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-head-move",
		SegmentID: "seg-head-move",
		SourceDir: repoDir,
	})
	if gErr != nil {
		t.Fatalf("prepare git worktree: %v", gErr)
	}
	if _, wErr := eng2.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    pGit.Lease.LeaseID,
		SegmentID:  "seg-head-move",
		TargetPath: "app.go",
		Content:    []byte("package app\n\nconst Version = 2 // task change\n"),
	}); wErr != nil {
		t.Fatalf("write app.go in worktree: %v", wErr)
	}

	// Master commits a conflicting change on main, moving HEAD forward from baseCommit.
	if err := os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package app\n\nconst Version = 99 // master commit\n"), 0o644); err != nil {
		t.Fatalf("write master app.go: %v", err)
	}
	runGitMust(t, repoDir, "add", "app.go")
	runGitMust(t, repoDir, "commit", "-m", "master advances head")
	movedHead := strings.TrimSpace(runGitMust(t, repoDir, "rev-parse", "HEAD"))
	// Master also leaves a fresh uncommitted file after bind.
	_ = os.WriteFile(filepath.Join(repoDir, "master_scratch.txt"), []byte("draft after pause"), 0o644)

	revHead, hErr := eng2.ReverifyWorkCopy(ctx, ReverifyWorkCopyRequest{
		LeaseID: pGit.Lease.LeaseID,
		Trigger: "pause_resume",
	})
	if hErr != nil {
		t.Fatalf("ReverifyWorkCopy after head move: %v", hErr)
	}
	if !revHead.BranchHeadMoved || revHead.BaseCommit != baseCommit || revHead.CurrentSourceHead != movedHead {
		t.Fatalf("expected BranchHeadMoved (%s -> %s), got %+v", baseCommit, movedHead, revHead)
	}
	if !revHead.MasterEditedSinceBind || !slices.Contains(revHead.MasterChangedFiles, "master_scratch.txt") {
		t.Fatalf("expected MasterEditedSinceBind detecting master_scratch.txt, got %+v", revHead)
	}

	// Read-only conflict check against the moved source HEAD!
	headConflict, hcErr := eng2.DetectWorkCopyConflicts(ctx, DetectConflictsRequest{
		LeftLeaseID: pGit.Lease.LeaseID,
		LeftLabel:   "task-head-move",
	})
	if hcErr != nil || !headConflict.HasConflicts || len(headConflict.Conflicts) != 1 || headConflict.Conflicts[0].Path != "app.go" {
		t.Fatalf("expected conflict against moved source HEAD, got err=%v rep=%+v", hcErr, headConflict)
	}

	// Simulate mid-flight deletion of the worktree directory -> AssertManagedWriteAllowed transitions lease to needs_verification.
	if err := os.RemoveAll(pGit.Lease.WorkCopyPath); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}
	if _, _, missWriteErr := eng2.AssertManagedWriteAllowed(pGit.Lease.LeaseID, "seg-head-move", "", "app.go"); missWriteErr == nil || missWriteErr.Code != "directory_missing" {
		t.Fatalf("expected directory_missing on deleted worktree write, got %+v", missWriteErr)
	}
	afterMissLease, _, _ := eng2.GetWorkCopyLease(pGit.Lease.LeaseID)
	if afterMissLease.Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected lease to transition to needs_verification after dir loss, got %s", afterMissLease.Status)
	}
}

// TestP304_SafeCleanupGuards verifies fail-closed cleanup invariants:
//   - Never deletes master's repository or non-Dorothy-owned directories.
//   - Never deletes active or needs_verification leases.
//   - Never deletes unarchived dirty worktrees (including post-archive unarchived edits!).
//   - Never deletes orphan untracked dirty worktrees without a verified lease.
func TestP304_SafeCleanupGuards(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"file.txt": "initial\n",
	})
	eng := startP304TestEngine(t, "", nil)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	// 1. Direct lease on master's repo -> cleanup MUST be refused even after release.
	pDirect, dErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID:     "seg-direct",
		SourceDir:     repoDir,
		DirectInPlace: true,
	})
	if dErr != nil {
		t.Fatalf("prepare direct: %v", dErr)
	}
	_, _ = eng.ReleaseWorkCopyLease(pDirect.Lease.LeaseID, "seg-direct", "done")
	if res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pDirect.Lease.LeaseID}); clErr == nil || res.RefusedCode != "not_dorothy_owned" {
		t.Fatalf("expected not_dorothy_owned refusal on master repo, got err=%v res=%+v", clErr, res)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "file.txt")); err != nil {
		t.Fatalf("master repo file must remain untouched: %v", err)
	}

	// 2. Active Dorothy-owned worktree -> cleanup MUST be refused.
	pWT, wtErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-cleanup",
		SegmentID: "seg-cleanup",
		SourceDir: repoDir,
	})
	if wtErr != nil {
		t.Fatalf("prepare worktree: %v", wtErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    pWT.Lease.LeaseID,
		SegmentID:  "seg-cleanup",
		TargetPath: "file.txt",
		Content:    []byte("dirty unarchived edit\n"),
	}); wErr != nil {
		t.Fatalf("write dirty file: %v", wErr)
	}
	if res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pWT.Lease.LeaseID}); clErr == nil || res.RefusedCode != "lease_not_released" {
		t.Fatalf("expected lease_not_released on active worktree, got err=%v res=%+v", clErr, res)
	}

	// 3. Released dirty worktree WITHOUT archived artifact -> cleanup MUST be refused!
	if _, rErr := eng.ReleaseWorkCopyLease(pWT.Lease.LeaseID, "seg-cleanup", "paused"); rErr != nil {
		t.Fatalf("release: %v", rErr)
	}
	if res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pWT.Lease.LeaseID}); clErr == nil || res.RefusedCode != "cleanup_refused_unarchived_dirty" {
		t.Fatalf("expected cleanup_refused_unarchived_dirty, got err=%v res=%+v", clErr, res)
	}

	// 4. Orphan untracked dirty directory under <data-dir>/worktrees/ -> cleanup MUST be refused!
	orphanDir := filepath.Join(eng.p304WorktreesRoot(), "orphan-dirty-wt")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}
	_ = os.WriteFile(filepath.Join(orphanDir, "unsaved.txt"), []byte("keep me"), 0o644)
	if res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{TargetPath: orphanDir}); clErr == nil || res.RefusedCode != "orphan_unverified_worktree" {
		t.Fatalf("expected orphan_unverified_worktree refusal, got err=%v res=%+v", clErr, res)
	}
	if _, err := os.Stat(filepath.Join(orphanDir, "unsaved.txt")); err != nil {
		t.Fatalf("orphan dirty directory must not be deleted: %v", err)
	}

	// 5. Post-archive dirty edit guard: archive v1, then mutate file again -> cleanup MUST refuse!
	pWT2, wt2Err := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-post-archive",
		SegmentID: "seg-post-archive",
		SourceDir: repoDir,
	})
	if wt2Err != nil {
		t.Fatalf("prepare worktree 2: %v", wt2Err)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    pWT2.Lease.LeaseID,
		SegmentID:  "seg-post-archive",
		TargetPath: "file.txt",
		Content:    []byte("archived v1 content\n"),
	}); wErr != nil {
		t.Fatalf("write v1: %v", wErr)
	}
	if _, subErr := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   pWT2.Lease.LeaseID,
		SegmentID: "seg-post-archive",
		Summary:   "v1 archived",
	}); subErr != nil {
		t.Fatalf("submit v1: %v", subErr)
	}
	// Mutate file AFTER archiving v1.
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    pWT2.Lease.LeaseID,
		SegmentID:  "seg-post-archive",
		TargetPath: "file.txt",
		Content:    []byte("UNARCHIVED post-v1 edit\n"),
	}); wErr != nil {
		t.Fatalf("write post-v1: %v", wErr)
	}
	if _, rErr := eng.ReleaseWorkCopyLease(pWT2.Lease.LeaseID, "seg-post-archive", "done"); rErr != nil {
		t.Fatalf("release wt2: %v", rErr)
	}
	if res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pWT2.Lease.LeaseID}); clErr == nil || res.RefusedCode != "cleanup_refused_unarchived_dirty" {
		t.Fatalf("expected post-archive dirty edit to refuse cleanup, got err=%v res=%+v", clErr, res)
	}

	// 6. Explicit discard confirmation cleans up ONLY the Dorothy-owned worktree safely.
	cleanOK, okErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{
		LeaseID:                pWT.Lease.LeaseID,
		AllowDiscardUnarchived: true,
		ConfirmReason:          "master_confirmed_discard_after_review",
	})
	if okErr != nil || !cleanOK.Cleaned {
		t.Fatalf("expected confirmed cleanup to succeed, got err=%v res=%+v", okErr, cleanOK)
	}
	if _, err := os.Stat(pWT.Lease.WorkCopyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cleaned worktree %q to be deleted", pWT.Lease.WorkCopyPath)
	}
	// Avoid unused import warning for time if needed in future assertions.
	_ = time.Second
}

// TestP304_ReviewRegressions_CleanupFailClosedOnDiffError verifies that
// CleanupOwnedWorkCopy fails closed (cleanup_refused_diff_failed) whenever diff
// collection fails (e.g. unreachable BaseCommit or broken Git metadata) instead
// of treating diff errors as clean and deleting unarchived dirty worktrees.
func TestP304_ReviewRegressions_CleanupFailClosedOnDiffError(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"file.txt": "base\n",
	})
	eng := startP304TestEngine(t, "", nil)

	pWT, err := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-diff-err",
		SegmentID: "seg-diff-err",
		SourceDir: repoDir,
	})
	if err != nil {
		t.Fatalf("prepare worktree: %v", err)
	}
	dirtyFile := filepath.Join(pWT.Lease.WorkCopyPath, "unsaved_work.txt")
	if wErr := os.WriteFile(dirtyFile, []byte("precious unarchived work\n"), 0o644); wErr != nil {
		t.Fatalf("write dirty file: %v", wErr)
	}
	if _, rErr := eng.ReleaseWorkCopyLease(pWT.Lease.LeaseID, "seg-diff-err", "done"); rErr != nil {
		t.Fatalf("release lease: %v", rErr)
	}
	// Corrupt BaseCommit to an unreachable SHA so collectGitWorkCopyDiff errors.
	if _, uErr := eng.store.UpdateWorkCopyLeaseAtomic(pWT.Lease.LeaseID, func(rec *model.WorkCopyLease) error {
		rec.BaseCommit = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		return nil
	}); uErr != nil {
		t.Fatalf("corrupt BaseCommit: %v", uErr)
	}

	res, clErr := eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{LeaseID: pWT.Lease.LeaseID})
	if clErr == nil || res.RefusedCode != "cleanup_refused_diff_failed" || res.Cleaned {
		t.Fatalf("expected cleanup_refused_diff_failed, got err=%v res=%+v", clErr, res)
	}
	if _, statErr := os.Stat(dirtyFile); statErr != nil {
		t.Fatalf("dirty file must NOT be deleted when diff verification fails: %v", statErr)
	}
}

// TestP304_ReviewRegressions_ConflictKinds_AddAdd_ModifyDelete_Binary verifies
// all non-trivial conflict kinds in DetectWorkCopyConflicts: add_add_conflict,
// modify_delete_conflict, and binary_conflict, without touching master's tree.
func TestP304_ReviewRegressions_ConflictKinds_AddAdd_ModifyDelete_Binary(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"to_delete.go": "package p\n\nconst Keep = true\n",
		"logo.bin":     string([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01}),
	})
	eng := startP304TestEngine(t, "", nil)

	pL, errL := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-left",
		SegmentID: "seg-left",
		SourceDir: repoDir,
	})
	if errL != nil {
		t.Fatalf("prepare left: %v", errL)
	}
	pR, errR := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-right",
		SegmentID: "seg-right",
		SourceDir: repoDir,
	})
	if errR != nil {
		t.Fatalf("prepare right: %v", errR)
	}

	// 1. add_add_conflict: both create shared_new.txt with divergent content.
	_, _ = eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pL.Lease.LeaseID, SegmentID: "seg-left", TargetPath: "shared_new.txt",
		Content: []byte("created by left\n"),
	})
	_, _ = eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pR.Lease.LeaseID, SegmentID: "seg-right", TargetPath: "shared_new.txt",
		Content: []byte("created by right\n"),
	})

	// 2. modify_delete_conflict: left deletes to_delete.go while right modifies it.
	if err := os.Remove(filepath.Join(pL.Lease.WorkCopyPath, "to_delete.go")); err != nil {
		t.Fatalf("remove left to_delete.go: %v", err)
	}
	_, _ = eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pR.Lease.LeaseID, SegmentID: "seg-right", TargetPath: "to_delete.go",
		Content: []byte("package p\n\nconst Keep = false\n"),
	})

	// 3. binary_conflict: both modify logo.bin with divergent binary bytes.
	_, _ = eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pL.Lease.LeaseID, SegmentID: "seg-left", TargetPath: "logo.bin",
		Content: []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xAA},
	})
	_, _ = eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pR.Lease.LeaseID, SegmentID: "seg-right", TargetPath: "logo.bin",
		Content: []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xBB},
	})

	rep, cErr := eng.DetectWorkCopyConflicts(ctx, DetectConflictsRequest{
		LeftLeaseID:  pL.Lease.LeaseID,
		RightLeaseID: pR.Lease.LeaseID,
		LeftLabel:    "left",
		RightLabel:   "right",
	})
	if cErr != nil {
		t.Fatalf("DetectWorkCopyConflicts: %v", cErr)
	}
	if !rep.HasConflicts || len(rep.Conflicts) != 3 {
		t.Fatalf("expected 3 conflicts (add_add, modify_delete, binary), got %+v", rep.Conflicts)
	}
	byPath := make(map[string]model.WorkCopyConflictEntry, len(rep.Conflicts))
	for _, c := range rep.Conflicts {
		byPath[c.Path] = c
	}
	if c := byPath["shared_new.txt"]; c.Kind != "add_add_conflict" || !strings.Contains(c.ConflictMarkers, "<<<<<<<") {
		t.Fatalf("expected add_add_conflict with markers for shared_new.txt, got %+v", c)
	}
	if c := byPath["to_delete.go"]; c.Kind != "modify_delete_conflict" {
		t.Fatalf("expected modify_delete_conflict for to_delete.go, got %+v", c)
	}
	if c := byPath["logo.bin"]; c.Kind != "binary_conflict" {
		t.Fatalf("expected binary_conflict for logo.bin, got %+v", c)
	}
}

// TestP304_ReviewRegressions_UTF8MultibyteCrossing8192Boundary verifies that
// valid UTF-8 text files whose multibyte characters (e.g. 3-byte Chinese runes)
// straddle the 8192-byte probe boundary are classified as text (not binary)
// across both diff archival and 3-way conflict detection.
func TestP304_ReviewRegressions_UTF8MultibyteCrossing8192Boundary(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("a", p304BinaryProbeBytes-1) // 8191 ASCII bytes -> next 3-byte Chinese rune crosses byte 8192!
	baseChinese := prefix + "中文基准行\n结尾行\n"
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"notes_zh.txt": baseChinese,
	})
	eng := startP304TestEngine(t, "", nil)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	pA, errA := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-zh-a",
		SegmentID: "seg-zh-a",
		SourceDir: repoDir,
	})
	if errA != nil {
		t.Fatalf("prepare A: %v", errA)
	}
	pB, errB := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:    "task-zh-b",
		SegmentID: "seg-zh-b",
		SourceDir: repoDir,
	})
	if errB != nil {
		t.Fatalf("prepare B: %v", errB)
	}

	// Write >8192-byte Chinese untracked + tracked files crossing byte 8192.
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pA.Lease.LeaseID, SegmentID: "seg-zh-a", TargetPath: "notes_zh.txt",
		Content: []byte(prefix + "中文任务A修改\n结尾行\n"),
	}); wErr != nil {
		t.Fatalf("write A tracked zh: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pA.Lease.LeaseID, SegmentID: "seg-zh-a", TargetPath: "untracked_zh.txt",
		Content: []byte(prefix + "中文未跟踪跨边界文本\n"),
	}); wErr != nil {
		t.Fatalf("write A untracked zh: %v", wErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID: pB.Lease.LeaseID, SegmentID: "seg-zh-b", TargetPath: "notes_zh.txt",
		Content: []byte(prefix + "中文任务B修改\n结尾行\n"),
	}); wErr != nil {
		t.Fatalf("write B tracked zh: %v", wErr)
	}

	artA, sErr := eng.SubmitWorkCopyResult(ctx, masterCaller, SubmitWorkCopyResultRequest{
		LeaseID:   pA.Lease.LeaseID,
		SegmentID: "seg-zh-a",
		Summary:   "UTF-8 boundary test",
	})
	if sErr != nil {
		t.Fatalf("SubmitWorkCopyResult A: %v", sErr)
	}
	for _, ch := range artA.ChangedFiles {
		if ch.IsBinary {
			t.Fatalf("UTF-8 Chinese file %q crossing 8192-byte boundary must NOT be classified as binary: %+v", ch.Path, ch)
		}
	}
	if !strings.Contains(artA.UnifiedDiff, "中文未跟踪跨边界文本") || !strings.Contains(artA.UnifiedDiff, "中文任务A修改") {
		t.Fatalf("expected Chinese text in unified diff, got:\n%s", artA.UnifiedDiff)
	}

	// 3-way conflict detection on notes_zh.txt MUST produce text content_conflict, NOT binary_conflict!
	rep, cErr := eng.DetectWorkCopyConflicts(ctx, DetectConflictsRequest{
		LeftLeaseID:  pA.Lease.LeaseID,
		RightLeaseID: pB.Lease.LeaseID,
		LeftLabel:    "task-zh-a",
		RightLabel:   "task-zh-b",
	})
	if cErr != nil || !rep.HasConflicts || len(rep.Conflicts) != 1 {
		t.Fatalf("expected 1 text conflict, got err=%v rep=%+v", cErr, rep)
	}
	if rep.Conflicts[0].Kind != "content_conflict" || !strings.Contains(rep.Conflicts[0].ConflictMarkers, "中文任务A修改") || !strings.Contains(rep.Conflicts[0].ConflictMarkers, "中文任务B修改") {
		t.Fatalf("expected UTF-8 content_conflict with Chinese markers, got %+v", rep.Conflicts[0])
	}
}

// TestP304_ReviewRegressions_StartupReconcileAndSpaceFilename verifies startup
// stale-PID lease reconciliation across restart and exact filename preservation
// (leading spaces) in captureMasterDirtySnapshots.
func TestP304_ReviewRegressions_StartupReconcileAndSpaceFilename(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"base.txt": "ok\n",
	})
	// Master creates an uncommitted file with a leading space in its filename.
	spaceName := " leading_space_draft.txt"
	if err := os.WriteFile(filepath.Join(repoDir, spaceName), []byte("master space draft\n"), 0o644); err != nil {
		t.Fatalf("write leading-space file: %v", err)
	}

	eng := startP304TestEngine(t, dataDir, nil)
	prep, pErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:      "task-reconcile",
		SegmentID:   "seg-reconcile",
		SourceDir:   repoDir,
		ExecutorPID: 888888,
	})
	if pErr != nil {
		t.Fatalf("prepare worktree: %v", pErr)
	}
	foundSpaceFile := false
	for _, snap := range prep.Lease.PreExistingDirtyFiles {
		if snap.Path == spaceName && snap.Exists && snap.SHA256 != "" {
			foundSpaceFile = true
		}
	}
	if !foundSpaceFile {
		t.Fatalf("expected PreExistingDirtyFiles to preserve exact filename %q with SHA-256, got %+v", spaceName, prep.Lease.PreExistingDirtyFiles)
	}

	// Restart Core and invoke ReconcileWorkCopyLeasesOnStartup -> dead PID becomes needs_verification.
	if err := eng.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}
	eng2 := startP304TestEngine(t, dataDir, nil)
	reports, recErr := eng2.ReconcileWorkCopyLeasesOnStartup(ctx, func(pid int) bool { return false })
	if recErr != nil || len(reports) != 1 || !reports[0].ExecutorProcessMissing || reports[0].Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected startup reconciliation to mark dead PID lease needs_verification, got err=%v reports=%+v", recErr, reports)
	}
}

// TestP304_DelegateWithWorkCopy_NonWaitableLaunchErrorPropagatesAndRollsBack verifies that
// non-waitable fork errors (e.g. 409 active_fork_cannot_replace_main) returned by
// ForkSegmentLossless are propagated directly by DelegateTaskWithIsolatedWorkCopy rather than
// swallowed into Waiting: true, roll back the provisional work copy lease/worktree, and never
// poison harness availability.
func TestP304_DelegateWithWorkCopy_NonWaitableLaunchErrorPropagatesAndRollsBack(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"main.go": "package main\n",
	})
	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-p304-nonwaitable",
	}
	eng := startP304TestEngine(t, "", spec)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	res, execErr := eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			Title:        "Reject main branch ref replacement",
			BranchRef:    "main",
			WorkspaceDir: repoDir,
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
		},
	})
	if execErr == nil || execErr.Status != http.StatusConflict || execErr.Code != "active_fork_cannot_replace_main" {
		t.Fatalf("expected 409 active_fork_cannot_replace_main error directly, got res=%+v err=%+v", res, execErr)
	}
	if res.Delegation.Waiting || res.Delegation.Delegated {
		t.Fatalf("non-waitable launch error must not return waiting or delegated result, got %+v", res.Delegation)
	}
	if avail, reason, ok := eng.GetHarnessAvailability(string(model.HarnessClaude)); ok && avail != model.AvailabilityAvailable {
		t.Fatalf("non-waitable launch error must not poison harness availability, got avail=%q reason=%q", avail, reason)
	}
	leases, lErr := eng.ListWorkCopyLeases("", "")
	if lErr != nil {
		t.Fatalf("ListWorkCopyLeases: %v", lErr)
	}
	for _, lease := range leases {
		if lease.Status == model.WorktreeLeaseActive {
			t.Fatalf("expected provisional work copy lease to be rolled back, found active lease: %+v", lease)
		}
		if lease.WorkCopyPath != "" && lease.WorkCopyPath != lease.SourceRootPath {
			if _, statErr := os.Stat(lease.WorkCopyPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected provisional isolated worktree %q to be cleaned up, statErr=%v", lease.WorkCopyPath, statErr)
			}
		}
	}
}

func TestP304_DelegateWithWorkCopy_PersistsForkMethodAndSealsSupersededAttempt(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"main.go": "package main\n",
	})
	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-p304-shared-pipeline",
	}
	eng := startP304TestEngine(t, "", spec)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	first, err1 := eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			Title:        "Isolated delegation parity check",
			WorkspaceDir: repoDir,
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
			Effort:       "high",
		},
	})
	if err1 != nil || !first.Delegation.Delegated || first.Delegation.Segment == nil {
		t.Fatalf("first isolated delegation failed: res=%+v err=%+v", first, err1)
	}
	firstSegID := first.Delegation.Segment.SegmentID
	var savedMethod1 string
	found1, mErr1 := eng.store.GetMetaJSON("p301:fork_method:"+firstSegID, &savedMethod1)
	if mErr1 != nil || !found1 || savedMethod1 == "" {
		t.Fatalf("expected persisted p301:fork_method for first isolated segment %q, got found=%v method=%q err=%v", firstSegID, found1, savedMethod1, mErr1)
	}

	second, err2 := eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
		Delegation: TaskDelegationRequest{
			TaskID:       first.Delegation.Task.ID,
			Title:        "Isolated delegation parity check retry",
			WorkspaceDir: repoDir,
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
			Effort:       "high",
		},
	})
	if err2 != nil || !second.Delegation.Delegated || second.Delegation.Segment == nil {
		t.Fatalf("second isolated delegation failed: res=%+v err=%+v", second, err2)
	}
	secondSegID := second.Delegation.Segment.SegmentID
	if secondSegID == firstSegID {
		t.Fatalf("expected distinct segment ID for retry attempt, both were %q", firstSegID)
	}
	var savedMethod2 string
	found2, mErr2 := eng.store.GetMetaJSON("p301:fork_method:"+secondSegID, &savedMethod2)
	if mErr2 != nil || !found2 || savedMethod2 == "" {
		t.Fatalf("expected persisted p301:fork_method for second isolated segment %q, got found=%v method=%q err=%v", secondSegID, found2, savedMethod2, mErr2)
	}

	firstSegNode, okSeg, segErr := eng.store.GetSegmentNode(firstSegID)
	if segErr != nil || !okSeg {
		t.Fatalf("GetSegmentNode(%q): ok=%v err=%v", firstSegID, okSeg, segErr)
	}
	if firstSegNode.Status != model.SegmentStatusSealed {
		t.Fatalf("expected superseded isolated attempt segment %q to be sealed, got status=%q", firstSegID, firstSegNode.Status)
	}
}

func TestP304_ExecuteDelegationPipeline_AfterAttemptCreatedFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"main.go": "package main\n",
	})
	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-p304-rebind-fail",
	}
	eng := startP304TestEngine(t, "", spec)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	parentNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}
	prep, pErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		SegmentID: "pending-delegate-rebind-test",
		SourceDir: repoDir,
		Reason:    "test_rebind_failure",
	})
	if pErr != nil {
		t.Fatalf("PrepareWorkCopy: %+v", pErr)
	}
	delReq := TaskDelegationRequest{
		Title:        "Fail closed on lease rebind",
		WorkspaceDir: prep.Lease.WorkCopyPath,
		Harness:      model.HarnessClaude,
		Model:        "claude-sonnet-4",
	}
	task, tErr := eng.ensureDelegationTask(masterCaller, delReq, parentNode, prep.WorkspaceID, prep.Lease.WorkCopyPath, "", model.HarnessClaude, "claude-sonnet-4")
	if tErr != nil {
		t.Fatalf("ensureDelegationTask: %+v", tErr)
	}

	var rollbackOrder []string
	var createdSegID string
	_, delErr := eng.executeDelegationPipeline(ctx, masterCaller, delegationPipelineParams{
		req:             delReq,
		parentNode:      parentNode,
		task:            task,
		workspaceID:     prep.WorkspaceID,
		workspaceDir:    prep.Lease.WorkCopyPath,
		worktreeLeaseID: prep.Lease.LeaseID,
		forkBrief:       "rebind failure test",
		targetHarness:   model.HarnessClaude,
		targetModel:     "claude-sonnet-4",
		boundary:        eng.BuildVerificationBoundaryNote(),
		onRollback: func() {
			rollbackOrder = append(rollbackOrder, "onRollback")
			_, _ = eng.ReleaseWorkCopyLease(prep.Lease.LeaseID, "pending-delegate-rebind-test", "test_rollback")
			if prep.CreatedIsolatedCopy {
				_, _ = eng.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{
					LeaseID:                prep.Lease.LeaseID,
					AllowDiscardUnarchived: true,
					ConfirmReason:          "test_rollback",
				})
			}
		},
		afterAttemptCreated: func(updatedTask model.ManagedTask, att model.TaskAttempt, childNode model.SegmentNode) (string, *ActionExecError) {
			createdSegID = childNode.SegmentID
			// Pass a mismatched expectedSegmentID so RebindWorkCopyLeaseIdentityAtomic fails.
			_, uErr := eng.store.RebindWorkCopyLeaseIdentityAtomic(
				prep.Lease.LeaseID,
				"wrong-provisional-holder",
				updatedTask.ID,
				att.ID,
				childNode.SegmentID,
			)
			if uErr != nil {
				return "workcopy_lease_rebind_failed", translateWorkCopyError(uErr)
			}
			return "", nil
		},
	})
	if delErr == nil || delErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 translated work copy error on rebind failure, got %+v", delErr)
	}
	if len(rollbackOrder) != 1 || rollbackOrder[0] != "onRollback" {
		t.Fatalf("expected onRollback to be called once, got %v", rollbackOrder)
	}
	if createdSegID == "" {
		t.Fatalf("expected afterAttemptCreated to receive created child segment ID")
	}
	var savedMethod string
	if found, _ := eng.store.GetMetaJSON("p301:fork_method:"+createdSegID, &savedMethod); found {
		t.Fatalf("did not expect p301:fork_method metadata to be persisted after rebind failure")
	}
	if slot, _ := eng.InspectDriverSlot(createdSegID); slot.Alive {
		t.Fatalf("expected rolled-back child slot %q to be closed, got %+v", createdSegID, slot)
	}
}

func TestP304_DelegateWithWorkCopy_ConcurrentSameTaskIDSerializes(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"main.go": "package main\n",
	})
	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-p304-concurrent-same-task",
	}
	eng := startP304TestEngine(t, "", spec)
	masterCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-master"}

	const sharedTaskID = "task-p304-concurrent-same-id"
	const workers = 2

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]DelegateWithWorkCopyResult, workers)
	errs := make([]*ActionExecError, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = eng.DelegateTaskWithIsolatedWorkCopy(ctx, masterCaller, DelegateWithWorkCopyRequest{
				Delegation: TaskDelegationRequest{
					TaskID:       sharedTaskID,
					Title:        "Concurrent isolated delegation serialization test",
					WorkspaceDir: repoDir,
					Harness:      model.HarnessClaude,
					Model:        "claude-sonnet-4",
					Effort:       "high",
				},
			})
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil || !results[i].Delegation.Delegated || results[i].Delegation.Segment == nil || results[i].Delegation.Grant == nil {
			t.Fatalf("worker %d failed: err=%+v res=%+v", i, errs[i], results[i])
		}
	}

	first, second := results[0], results[1]
	if first.Delegation.Registration.AttemptEpoch == second.Delegation.Registration.AttemptEpoch {
		t.Fatalf("expected distinct attempt epochs, both were %d", first.Delegation.Registration.AttemptEpoch)
	}
	if first.Delegation.Registration.AttemptEpoch > second.Delegation.Registration.AttemptEpoch {
		first, second = second, first
	}

	if first.Delegation.Registration.BranchRef == second.Delegation.Registration.BranchRef ||
		first.Delegation.Registration.SegmentID == second.Delegation.Registration.SegmentID ||
		first.Delegation.Registration.AttemptID == second.Delegation.Registration.AttemptID ||
		first.WorkCopy.Lease.LeaseID == second.WorkCopy.Lease.LeaseID {
		t.Fatalf("concurrent isolated delegations collided: first=%+v second=%+v", first.Delegation.Registration, second.Delegation.Registration)
	}

	// Earlier attempt must be superseded: segment sealed and bearer token revoked.
	firstSegNode, okFirst, segErr1 := eng.store.GetSegmentNode(first.Delegation.Registration.SegmentID)
	if segErr1 != nil || !okFirst {
		t.Fatalf("GetSegmentNode(first): ok=%v err=%v", okFirst, segErr1)
	}
	if firstSegNode.Status != model.SegmentStatusSealed {
		t.Fatalf("expected superseded attempt segment %q to be sealed, got status=%q", firstSegNode.SegmentID, firstSegNode.Status)
	}
	if _, authErr := eng.auth.AuthenticateBearer("Bearer " + first.Delegation.Grant.Token); authErr == nil {
		t.Fatalf("expected superseded attempt token to be revoked")
	}

	// Winning (latest epoch) attempt must remain active, with a valid token and bound work-copy lease.
	secondSegNode, okSecond, segErr2 := eng.store.GetSegmentNode(second.Delegation.Registration.SegmentID)
	if segErr2 != nil || !okSecond {
		t.Fatalf("GetSegmentNode(second): ok=%v err=%v", okSecond, segErr2)
	}
	if secondSegNode.Status != model.SegmentStatusActive {
		t.Fatalf("expected winning attempt segment %q to remain active, got status=%q", secondSegNode.SegmentID, secondSegNode.Status)
	}
	if _, authErr := eng.auth.AuthenticateBearer("Bearer " + second.Delegation.Grant.Token); authErr != nil {
		t.Fatalf("expected winning attempt token to remain valid, got err=%v", authErr)
	}

	taskRec, okTask, taskErr := eng.store.GetTask(sharedTaskID)
	if taskErr != nil || !okTask {
		t.Fatalf("GetTask(%q): ok=%v err=%v", sharedTaskID, okTask, taskErr)
	}
	if taskRec.ActiveAttemptID != second.Delegation.Registration.AttemptID {
		t.Fatalf("expected task ActiveAttemptID=%q, got %q", second.Delegation.Registration.AttemptID, taskRec.ActiveAttemptID)
	}

	winLease, okLease, leaseErr := eng.GetWorkCopyLease(second.WorkCopy.Lease.LeaseID)
	if leaseErr != nil || !okLease {
		t.Fatalf("GetWorkCopyLease(winning): ok=%v err=%v", okLease, leaseErr)
	}
	if winLease.Status != model.WorktreeLeaseActive ||
		winLease.TaskID != sharedTaskID ||
		winLease.AttemptID != second.Delegation.Registration.AttemptID ||
		winLease.SegmentID != second.Delegation.Registration.SegmentID {
		t.Fatalf("expected winning work-copy lease bound to active attempt, got %+v", winLease)
	}
}
