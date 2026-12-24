package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

// --- Deterministic P4-01 test harness (Windows-compatible, isolated temp repos) ---

type p401Harness struct {
	t        *testing.T
	ctx      context.Context
	clock    *p216Clock
	eng      *core.Engine
	acp      *p216BlockingACPFactory
	gw       *p216EngineGateway
	state    *State
	sidebar  *SidebarManager
	backend  *FakeWebViewBackend
	kanban   *KanbanApp
	dlv      *KanbanDeliverablesController
	launcher *p401FakeToolLauncher
	owner    model.CallerIdentity
	repoDir  string
}

type p401FakeToolLauncher struct {
	mu          sync.Mutex
	available   map[string]bool
	openCalls   []string
	failMessage string
}

func newP401FakeToolLauncher(avail map[string]bool) *p401FakeToolLauncher {
	cp := make(map[string]bool, len(avail))
	for k, v := range avail {
		cp[k] = v
	}
	return &p401FakeToolLauncher{available: cp}
}

func (f *p401FakeToolLauncher) SetAvailable(toolID string, ok bool) {
	f.mu.Lock()
	f.available[toolID] = ok
	f.mu.Unlock()
}

func (f *p401FakeToolLauncher) Probe(toolID string) ExternalToolSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := strings.TrimSpace(toolID)
	if id == "" {
		id = "vscode"
	}
	ok := f.available[id]
	spec := ExternalToolSpec{
		ToolID:      id,
		DisplayName: "VS Code",
		Command:     "code",
		Available:   ok,
	}
	if id == "system_default" {
		spec.DisplayName = "系统默认程序"
	}
	if !ok {
		spec.Reason = fmt.Sprintf("模拟环境：外部工具 %s 未安装或不可用", spec.DisplayName)
	}
	return spec
}

func (f *p401FakeToolLauncher) Open(_ context.Context, toolID, targetPath string, line int) (ExternalToolOpenResult, error) {
	spec := f.Probe(toolID)
	if !spec.Available {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   targetPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: targetPath,
			ErrorCode:    "external_tool_unavailable",
			FallbackHint: "外部工具不可用；已保留看板只读差异与可复制路径。",
		}, ErrExternalToolUnavailable
	}
	if _, err := os.Stat(targetPath); err != nil {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   targetPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: targetPath,
			ErrorCode:    "file_missing",
			FallbackHint: "原路径文件已缺失，已保留归档差异。",
		}, ErrDeliverableFileMissing
	}
	f.mu.Lock()
	f.openCalls = append(f.openCalls, fmt.Sprintf("%s:%s:%d", spec.ToolID, targetPath, line))
	f.mu.Unlock()
	return ExternalToolOpenResult{
		Opened:       true,
		Tool:         spec,
		TargetPath:   targetPath,
		Line:         line,
		CopyablePath: targetPath,
	}, nil
}

func (f *p401FakeToolLauncher) OpenCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.openCalls))
	copy(out, f.openCalls)
	return out
}

func p401RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func p401InitGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	p401RunGit(t, dir, "init", "-b", "main")
	p401RunGit(t, dir, "config", "user.name", "Dorothy Test")
	p401RunGit(t, dir, "config", "user.email", "dorothy-test@example.invalid")
	p401RunGit(t, dir, "config", "core.autocrlf", "false")

	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir parent: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("config.go", "package app\n\nconst TimeoutSeconds = 5\nconst MaxRetries = 2\n")
	mustWrite("handler.go", "package app\n\nfunc Handle() string {\n\treturn \"ok\"\n}\n")
	p401RunGit(t, dir, "add", ".")
	p401RunGit(t, dir, "commit", "-m", "initial commit")
	return dir
}

func newP401Harness(t *testing.T, optsOverride *KanbanDeliverablesOptions) *p401Harness {
	t.Helper()
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	clk := newP216Clock(baseTime)

	dataDir := filepath.Join(t.TempDir(), "core-data")
	acpFac := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acpFac, time.Hour)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p216Owner()
	gw := &p216EngineGateway{eng: eng}
	st := NewStateFromSnapshot(eng.Snapshot(), OverlayNone)
	backend := NewFakeWebViewBackend()
	st.SetWebViewBackend(backend)
	sb := st.Sidebar()

	kanban, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb,
		State:       st,
		Gateway:     gw,
		OwnerCaller: owner,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}

	launcher := newP401FakeToolLauncher(map[string]bool{"vscode": true, "system_default": true})
	dlvOpts := KanbanDeliverablesOptions{
		Provider:     eng,
		ToolLauncher: launcher,
		Now:          clk.Now,
	}
	if optsOverride != nil {
		if optsOverride.LargeFileThresholdBytes > 0 {
			dlvOpts.LargeFileThresholdBytes = optsOverride.LargeFileThresholdBytes
		}
		if optsOverride.DefaultSliceBytes > 0 {
			dlvOpts.DefaultSliceBytes = optsOverride.DefaultSliceBytes
		}
		if optsOverride.ToolLauncher != nil {
			dlvOpts.ToolLauncher = optsOverride.ToolLauncher
		}
	}

	dlv, err := NewKanbanDeliverables(kanban, dlvOpts)
	if err != nil {
		t.Fatalf("NewKanbanDeliverables: %v", err)
	}

	repoDir := p401InitGitRepo(t)
	return &p401Harness{
		t:        t,
		ctx:      ctx,
		clock:    clk,
		eng:      eng,
		acp:      acpFac,
		gw:       gw,
		state:    st,
		sidebar:  sb,
		backend:  backend,
		kanban:   kanban,
		dlv:      dlv,
		launcher: launcher,
		owner:    owner,
		repoDir:  repoDir,
	}
}

func (h *p401Harness) latestKanbanHTML() string {
	insts := h.backend.Instances()
	for i := len(insts) - 1; i >= 0; i-- {
		if insts[i] != nil && !insts[i].IsDestroyed() {
			return insts[i].HTML()
		}
	}
	return ""
}

type p401SeededTask struct {
	Task   model.ManagedTask
	Lease  model.WorkCopyLease
	Bundle model.WorkCopyArtifactBundle
}

func (h *p401Harness) seedGitTaskWithArtifact(
	title string,
	criteria []string,
	files map[string]string,
	checks []model.WorkCopyTestEvidence,
	summary string,
) p401SeededTask {
	h.t.Helper()

	ws, _, err := h.eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: h.repoDir})
	if err != nil {
		h.t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	taskSlug := sanitizeDiffIDPart(title) + "-" + fmt.Sprintf("%d", h.clock.Now().UnixNano()%100000)
	branchRef := "task/" + taskSlug
	taskID := "task-" + taskSlug
	forkRes := p216ForkTaskSegment(h.t, h.eng, ws.ID, branchRef, taskID, h.repoDir, model.HarnessCodex, "gpt-5")
	task := p216CreateTask(h.t, h.eng, model.TaskCreateRequest{
		ID:                 taskID,
		Kind:               model.TaskKindInternalFork,
		Title:              title,
		WorkspaceID:        ws.ID,
		SegmentID:          forkRes.Segment.SegmentID,
		BranchRef:          forkRes.Branch.Ref,
		AcceptanceCriteria: criteria,
		Harness:            model.HarnessCodex,
		Model:              "gpt-5",
	})

	prep, execErr := h.eng.PrepareWorkCopy(h.ctx, core.PrepareWorkCopyRequest{
		TaskID:      task.ID,
		AttemptID:   task.ActiveAttemptID,
		SegmentID:   forkRes.Segment.SegmentID,
		WorkspaceID: ws.ID,
		SourceDir:   h.repoDir,
	})
	if execErr != nil {
		h.t.Fatalf("PrepareWorkCopy: %v", execErr)
	}

	for rel, content := range files {
		if _, wErr := h.eng.WriteManagedFile(core.ManagedWriteRequest{
			LeaseID:    prep.Lease.LeaseID,
			SegmentID:  forkRes.Segment.SegmentID,
			AttemptID:  task.ActiveAttemptID,
			TargetPath: rel,
			Content:    []byte(content),
		}); wErr != nil {
			h.t.Fatalf("WriteManagedFile %s: %v", rel, wErr)
		}
	}

	bundle, execErr := h.eng.SubmitWorkCopyResult(h.ctx, h.owner, core.SubmitWorkCopyResultRequest{
		LeaseID:      prep.Lease.LeaseID,
		SegmentID:    forkRes.Segment.SegmentID,
		AttemptID:    task.ActiveAttemptID,
		Summary:      summary,
		TestEvidence: checks,
	})
	if execErr != nil {
		h.t.Fatalf("SubmitWorkCopyResult: %v", execErr)
	}

	// Re-fetch latest task version after artifact binding.
	if resp, gErr := h.eng.ExecuteAction(h.ctx, h.owner, model.ActionInvokeRequest{
		Action:    model.ActionTaskGet,
		TargetID:  task.ID,
		Workspace: ws.ID,
	}); gErr == nil {
		if latestTask, ok := resp.Data.(model.ManagedTask); ok {
			task = latestTask
		}
	}
	return p401SeededTask{
		Task:   task,
		Lease:  prep.Lease,
		Bundle: bundle,
	}
}

// --- Test 1: Reuse side Kanban WebView to show goal, base, diffs, failed checks, locations & missing-evidence honesty ---

func TestP401_OpenDeliverablesReusesKanbanWebViewAndShowsRealArtifacts(t *testing.T) {
	h := newP401Harness(t, nil)

	// Write a real failed-check log inside the repo worktree later via PrepareWorkCopy;
	// first create task with real Git diff + 1 passing check + 1 failing check.
	seeded := h.seedGitTaskWithArtifact(
		"优化超时配置与处理器",
		[]string{"将默认超时提升至 15 秒", "补充单测并通过检查"},
		map[string]string{
			"config.go":  "package app\n\nconst TimeoutSeconds = 15\nconst MaxRetries = 3\n",
			"handler.go": "package app\n\nfunc Handle() string {\n\treturn \"ok-v2\"\n}\n",
		},
		[]model.WorkCopyTestEvidence{
			{Command: "go vet ./...", Passed: true, ExitCode: 0, Summary: "go vet clean"},
			{Command: "go test ./...", Passed: false, ExitCode: 1, Summary: "TestTimeoutEdge failed: expected 15 got 5"},
		},
		"更新了超时参数与处理器返回值，尚有 1 项边界测试失败待修。",
	)

	// Also seed a second task with NO artifacts/workcopy to verify honest evidence gaps.
	noArtTask := p216CreateTask(t, h.eng, model.TaskCreateRequest{
		ID:          "task-no-artifact-1",
		Kind:        model.TaskKindInternalFork,
		Title:       "仅有标题尚未产出差异的任务",
		WorkspaceID: seeded.Task.Workspace,
	})

	// Open Kanban side WebView once and record its ViewID & Origin.
	openSnap, err := h.kanban.Open(h.ctx, false)
	if err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	origViewID := openSnap.ViewID
	origOrigin := openSnap.Origin

	// Open task deliverables inside the SAME side WebView.
	snap, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables: %v", err)
	}

	// Verify exact reuse of the Kanban side WebView (no second panel/app created).
	sbSnap := h.sidebar.Snapshot()
	if len(sbSnap.OpenTabs) != 1 || sbSnap.OpenTabs[0].AppID != KanbanAppID {
		t.Fatalf("expected single reused Kanban side WebView, got tabs=%+v", sbSnap.OpenTabs)
	}
	if sbSnap.ActivePanel == nil || sbSnap.ActivePanel.ViewID != origViewID || sbSnap.ActivePanel.Origin != origOrigin {
		t.Fatalf("expected reused ViewID=%s Origin=%s, got %+v", origViewID, origOrigin, sbSnap.ActivePanel)
	}

	// Verify target, actual base, diffs, failed checks, and artifact locations.
	if !snap.Base.BaseLocated || snap.Base.BaseCommit == "" || snap.Base.ArtifactVersion != 1 {
		t.Fatalf("expected verified base commit & v1 artifact, got %+v", snap.Base)
	}
	if snap.Base.SourceSegmentID != seeded.Task.SegmentID {
		t.Fatalf("expected source segment %s, got %s", seeded.Task.SegmentID, snap.Base.SourceSegmentID)
	}
	if len(snap.AcceptanceCriteria) != 2 {
		t.Fatalf("expected 2 acceptance criteria, got %+v", snap.AcceptanceCriteria)
	}
	if len(snap.Files) != 2 {
		t.Fatalf("expected 2 changed files, got %d", len(snap.Files))
	}
	foundConfigDiff := false
	for _, f := range snap.Files {
		if f.Path == "config.go" && strings.Contains(f.FileDiff, "+const TimeoutSeconds = 15") {
			foundConfigDiff = true
		}
	}
	if !foundConfigDiff {
		t.Fatalf("expected real unified diff for config.go, got files=%+v", snap.Files)
	}
	if len(snap.FailedChecks) != 1 || snap.FailedChecks[0].ExitCode != 1 || !strings.Contains(snap.FailedChecks[0].Summary, "TestTimeoutEdge") {
		t.Fatalf("expected 1 failed check with output summary, got %+v", snap.FailedChecks)
	}
	if len(snap.ArtifactLocations) < 4 {
		t.Fatalf("expected manifest, patch, test_evidence, workcopy locations, got %+v", snap.ArtifactLocations)
	}
	if snap.ExecutionTriggered {
		t.Fatalf("opening deliverables must never trigger execution")
	}

	// Verify mounted WebView HTML actually received the deliverables view (no secrets).
	rendered := h.latestKanbanHTML()
	if !strings.Contains(rendered, "优化超时配置与处理器") || !strings.Contains(rendered, "TestTimeoutEdge") || !strings.Contains(rendered, "返回任务卡") {
		t.Fatalf("rendered deliverables HTML missing expected sections")
	}

	// Open task with no archived artifacts -> honest MissingEvidence, BaseLocated=false, zero guessing.
	gapSnap, err := h.dlv.OpenTaskDeliverables(h.ctx, noArtTask.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables(noArt): %v", err)
	}
	if gapSnap.Base.BaseLocated {
		t.Fatalf("expected BaseLocated=false when task has no workcopy/artifact")
	}
	if len(gapSnap.MissingEvidence) < 2 {
		t.Fatalf("expected explicit missing evidence notes, got %+v", gapSnap.MissingEvidence)
	}
	if len(gapSnap.Files) != 0 {
		t.Fatalf("must not fabricate files when no artifact exists")
	}
}

// --- Test 2: V4-01 Same-named files across two tasks, switch tasks, ask about first diff ---

func TestP401_V401_SameNamedFilesAcrossTwoTasksSwitchAndAskFirstDiff(t *testing.T) {
	h := newP401Harness(t, nil)

	taskA := h.seedGitTaskWithArtifact(
		"任务A-调整超时15秒",
		[]string{"超时改为 15 秒"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 15\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "A passed"}},
		"任务 A 修改了 config.go 超时为 15 秒。",
	)

	h.clock.Advance(2 * time.Second)
	taskB := h.seedGitTaskWithArtifact(
		"任务B-调整超时99秒",
		[]string{"超时改为 99 秒"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 99\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "B passed"}},
		"任务 B 修改了同名 config.go 超时为 99 秒。",
	)

	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}

	// Step 1: Open config.go from Task A.
	sessA, err := h.dlv.OpenFileDiff(h.ctx, taskA.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff(A/config.go): %v", err)
	}
	// Step 2: Switch to Task B and open same-named config.go from Task B.
	if _, err := h.kanban.SelectCard(taskB.Task.ID); err != nil {
		t.Fatalf("SelectCard(B): %v", err)
	}
	sessB, err := h.dlv.OpenFileDiff(h.ctx, taskB.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff(B/config.go): %v", err)
	}
	if sessA.DiffSessionID == sessB.DiffSessionID {
		t.Fatalf("same-named files from two tasks must produce distinct DiffSessionIDs")
	}

	// Step 3: While Task B is currently active, freeze a question reference targeting the FIRST diff (Task A v1).
	refA, err := h.dlv.FreezeDiffRef("req-ask-first", sessA.DiffSessionID, "L3", "const TimeoutSeconds = 15")
	if err != nil {
		t.Fatalf("FreezeDiffRef: %v", err)
	}
	if refA.AllowInMemoryOrDream() || refA.AllowInBackgroundDelegation() {
		t.Fatalf("transient diff ref must never enter memory/dream or background delegation")
	}

	// Step 4: Even if Task A later produces a newer artifact v2, asking about the first diff
	// MUST still point to Task A v1 (original version) while honestly noting v2 exists.
	if _, wErr := h.eng.WriteManagedFile(core.ManagedWriteRequest{
		LeaseID:    taskA.Lease.LeaseID,
		SegmentID:  taskA.Task.SegmentID,
		AttemptID:  taskA.Task.ActiveAttemptID,
		TargetPath: "config.go",
		Content:    []byte("package app\n\nconst TimeoutSeconds = 30\nconst MaxRetries = 2\n"),
	}); wErr != nil {
		t.Fatalf("WriteManagedFile(A v2): %v", wErr)
	}
	bundleAv2, execErr := h.eng.SubmitWorkCopyResult(h.ctx, h.owner, core.SubmitWorkCopyResultRequest{
		LeaseID:   taskA.Lease.LeaseID,
		SegmentID: taskA.Task.SegmentID,
		AttemptID: taskA.Task.ActiveAttemptID,
		Summary:   "任务 A 第二版改为 30 秒",
	})
	if execErr != nil || bundleAv2.ArtifactVersion != 2 {
		t.Fatalf("SubmitWorkCopyResult(A v2): err=%v v=%d", execErr, bundleAv2.ArtifactVersion)
	}

	qCtx, err := h.dlv.ResolveDiffQuestion("req-ask-first", "第一份差异里为什么把超时改成了 15 秒？")
	if err != nil {
		t.Fatalf("ResolveDiffQuestion: %v", err)
	}
	if qCtx.Ref.TaskID != taskA.Task.ID ||
		qCtx.Ref.SourceSegmentID != taskA.Task.SegmentID ||
		qCtx.Ref.ArtifactVersion != 1 ||
		qCtx.Ref.ArtifactID != taskA.Bundle.ArtifactID ||
		qCtx.Ref.BaseCommit != taskA.Bundle.BaseCommit ||
		qCtx.Ref.FilePath != "config.go" {
		t.Fatalf("frozen ref drifted! got %+v, want taskA v1 (%s)", qCtx.Ref, taskA.Bundle.ArtifactID)
	}
	if !strings.Contains(qCtx.ArchivedDiffExcerpt, "TimeoutSeconds = 15") || strings.Contains(qCtx.ArchivedDiffExcerpt, "TimeoutSeconds = 99") {
		t.Fatalf("resolved diff excerpt mixed up tasks: %s", qCtx.ArchivedDiffExcerpt)
	}
	if !qCtx.TargetDrifted || qCtx.NewerArtifactVersion != 2 || !qCtx.LiveFileChanged {
		t.Fatalf("expected honest drift notification for v2 + disk change, got %+v", qCtx)
	}
	if qCtx.FetchedUnrelatedFiles || qCtx.WokeExecution {
		t.Fatalf("question resolution must not read unrelated files or wake execution")
	}

	// Release transient ref -> subsequent resolve must fail cleanly with ErrDiffRefReleased.
	if !h.dlv.ReleaseDiffRef("req-ask-first") {
		t.Fatalf("expected ReleaseDiffRef to return true")
	}
	if _, err := h.dlv.ResolveDiffQuestion("req-ask-first", "again"); !errors.Is(err, ErrDiffRefReleased) {
		t.Fatalf("expected ErrDiffRefReleased after release, got %v", err)
	}
}

// --- Test 3: V4-01 Reopen Kanban reads cached/bound deliverables without re-executing work ---

func TestP401_V401_ReopenKanbanReadsCachedAndArchivedDeliverablesWithoutReexecution(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"可重开复查任务",
		[]string{"重开看板不重新执行工作"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 20\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "all green"}},
		"已完成并归档 v1 产物。",
	)

	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open #1: %v", err)
	}
	snap1, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables #1: %v", err)
	}
	if snap1.FromCache {
		t.Fatalf("first load should read from persisted archive, not cache")
	}
	readsAfterFirst := h.dlv.Metrics().ArtifactStoreReads
	if readsAfterFirst != 1 {
		t.Fatalf("expected 1 archive store read, got %d", readsAfterFirst)
	}

	// Close Kanban completely and reopen -> must serve cached bound deliverables with ZERO re-execution.
	if !h.kanban.Close() {
		t.Fatalf("expected kanban.Close to return true")
	}
	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open #2: %v", err)
	}
	snap2, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables #2: %v", err)
	}
	if !snap2.FromCache {
		t.Fatalf("reopening Kanban must reuse cached deliverables")
	}
	if snap2.ExecutionTriggered || h.dlv.Metrics().TaskExecutionsTriggered != 0 {
		t.Fatalf("reopening Kanban must never trigger task re-execution")
	}
	if h.dlv.Metrics().CacheHits != 1 || h.dlv.Metrics().ArtifactStoreReads != readsAfterFirst {
		t.Fatalf("expected cache hit without redundant store read, metrics=%+v", h.dlv.Metrics())
	}
	if h.kanban.Metrics().ActualModelWakeCount != 0 || h.acp.prompts.Load() != 0 {
		t.Fatalf("reopening Kanban must trigger 0 model wakes/prompts, got wake=%d prompts=%d",
			h.kanban.Metrics().ActualModelWakeCount, h.acp.prompts.Load())
	}

	// Cold-reopen with a brand-new controller (empty memory cache): reads persisted P3-04 archive, STILL 0 executions.
	coldDlv, err := NewKanbanDeliverables(h.kanban, KanbanDeliverablesOptions{
		Provider:     h.eng,
		ToolLauncher: h.launcher,
		Now:          h.clock.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanDeliverables(cold): %v", err)
	}
	coldSnap, err := coldDlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false)
	if err != nil {
		t.Fatalf("cold OpenTaskDeliverables: %v", err)
	}
	if coldSnap.Base.ArtifactID != seeded.Bundle.ArtifactID || len(coldSnap.Files) != 1 {
		t.Fatalf("cold reopen failed to restore persisted artifact bundle: %+v", coldSnap)
	}
	if coldSnap.ExecutionTriggered || coldDlv.Metrics().TaskExecutionsTriggered != 0 || h.acp.prompts.Load() != 0 {
		t.Fatalf("cold reopen must never re-execute work or wake model")
	}
}

// --- Test 4: Version-bound follow-up requirements, explicit fork-segment takeover, and channel security ---

func TestP401_FollowUpRequirementAndExplicitForkSegmentTakeover(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"支持补充要求与接管分叉段",
		[]string{"保留兼容默认值"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 12\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "ok"}},
		"初版改动",
	)

	openSnap, err := h.kanban.Open(h.ctx, false)
	if err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	sess, err := h.dlv.OpenFileDiff(h.ctx, seeded.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff: %v", err)
	}

	// Opening a diff MUST NOT implicitly take over the segment.
	cardBefore, _ := h.kanban.Card(seeded.Task.ID)
	if cardBefore.TakenOver {
		t.Fatalf("viewing a diff must remain read-only and never implicitly take over segment")
	}

	// Append a follow-up requirement anchored to this exact diff version -> routed via segment steer.
	fu, err := h.dlv.AppendDiffFollowUp(h.ctx, sess.DiffSessionID, "请把 MaxRetries 也保留为 2 并补充注释", "L3-L4", false, nil)
	if err != nil {
		t.Fatalf("AppendDiffFollowUp: %v", err)
	}
	if fu.DeliveryMode != "steer_soft" || fu.SteerResponse == nil {
		t.Fatalf("expected steer_soft delivery on active non-taken-over segment, got %+v", fu)
	}
	if !strings.Contains(fu.AnchoredMessage, "task_id="+seeded.Task.ID) ||
		!strings.Contains(fu.AnchoredMessage, "artifact=v1") ||
		!strings.Contains(fu.AnchoredMessage, "file=config.go") {
		t.Fatalf("follow-up missing version anchor: %s", fu.AnchoredMessage)
	}

	// Explicitly switch into / take over the bound task fork segment for direct master input.
	takeRes, err := h.dlv.TakeoverBoundSegmentForDiff(h.ctx, sess.DiffSessionID, cardBefore.ControlVersion, "master", "接管修改边界逻辑")
	if err != nil {
		t.Fatalf("TakeoverBoundSegmentForDiff: %v", err)
	}
	if !takeRes.Branch.TakenOver || takeRes.Branch.Controller != "master" {
		t.Fatalf("expected taken over by master, got %+v", takeRes.Branch)
	}

	ctrlVer := takeRes.Branch.ControlVersion
	msgRes, err := h.dlv.SendDirectInputToTakenOverDiff(h.ctx, sess.DiffSessionID, "这里直接由我补充一行超时兜底", &ctrlVer)
	if err != nil {
		t.Fatalf("SendDirectInputToTakenOverDiff: %v", err)
	}
	if msgRes.Message.Speaker != model.SpeakerMaster || !strings.Contains(msgRes.Message.Text, "file=config.go") {
		t.Fatalf("unexpected direct master message: %+v", msgRes.Message)
	}

	// Verify HandleViewCommand enforces live ViewBinding (valid works, bad token / origin / privileged rejected).
	binding, ok := h.sidebar.BindingFor(KanbanAppID)
	if !ok {
		t.Fatalf("expected live Kanban binding")
	}
	if _, err := h.dlv.HandleViewCommand(h.ctx, DeliverablesViewCommand{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		Action:       "switch_tab",
		Tab:          "checks",
	}); err != nil {
		t.Fatalf("valid HandleViewCommand failed: %v", err)
	}
	if _, err := h.dlv.HandleViewCommand(h.ctx, DeliverablesViewCommand{
		ViewID:       openSnap.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       "https://evil.example",
		ChannelToken: binding.ChannelToken,
		Action:       "open_deliverables",
		TaskID:       seeded.Task.ID,
	}); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected ErrViewOriginMismatch for foreign origin, got %v", err)
	}
	if _, err := h.dlv.HandleViewCommand(h.ctx, DeliverablesViewCommand{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: "wrong-token",
		Action:       "open_deliverables",
		TaskID:       seeded.Task.ID,
	}); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("expected ErrViewChannelRevoked for bad token, got %v", err)
	}

	// Release segment cleanly back to automated control.
	relRes, err := h.dlv.ReleaseBoundSegmentForDiff(h.ctx, sess.DiffSessionID, ctrlVer, "主人已完成接管补充")
	if err != nil {
		t.Fatalf("ReleaseBoundSegmentForDiff: %v", err)
	}
	if relRes.Branch.TakenOver {
		t.Fatalf("expected segment released back to automated control")
	}
}

// --- Test 5: Large files (on-demand chunks), binary files, missing files & unavailable external tools ---

func TestP401_Degradation_LargeBinaryMissingFilesAndUnavailableExternalTool(t *testing.T) {
	customOpts := &KanbanDeliverablesOptions{
		LargeFileThresholdBytes: 64 * 1024, // 64 KiB threshold for fast deterministic test
		DefaultSliceBytes:       16 * 1024, // 16 KiB chunks
	}
	h := newP401Harness(t, customOpts)

	// Use a non-Git isolated directory to also validate non-Git BaseFingerprint deliverables!
	nonGitSrc := filepath.Join(t.TempDir(), "non-git-project")
	if err := os.MkdirAll(nonGitSrc, 0o755); err != nil {
		t.Fatalf("mkdir non-git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonGitSrc, "notes.txt"), []byte("initial line\n"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	ws, _, err := h.eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: nonGitSrc})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace(non-git): %v", err)
	}
	forkRes := p216ForkTaskSegment(t, h.eng, ws.ID, "task/nongit-degrade", "task-nongit-degrade", nonGitSrc, model.HarnessCodex, "gpt-5")
	task := p216CreateTask(t, h.eng, model.TaskCreateRequest{
		ID:          "task-nongit-degrade",
		Kind:        model.TaskKindInternalFork,
		Title:       "大文件、二进制、缺失与原工具降级",
		WorkspaceID: ws.ID,
		SegmentID:   forkRes.Segment.SegmentID,
		BranchRef:   forkRes.Branch.Ref,
	})

	prep, execErr := h.eng.PrepareWorkCopy(h.ctx, core.PrepareWorkCopyRequest{
		TaskID:                     task.ID,
		AttemptID:                  task.ActiveAttemptID,
		SegmentID:                  forkRes.Segment.SegmentID,
		WorkspaceID:                ws.ID,
		SourceDir:                  nonGitSrc,
		PreferIsolatedDirForNonGit: true,
	})
	if execErr != nil {
		t.Fatalf("PrepareWorkCopy(non-git): %v", execErr)
	}

	// 1. Large text file (~100 KiB > 64 KiB threshold)
	largePayload := strings.Repeat("line-of-large-deliverable-data-0123456789abcdef\n", 2200)
	// 2. Binary file (PNG-like header with NUL bytes)
	binPayload := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}, bytes.Repeat([]byte{0x00, 0xff, 0x42}, 64)...)
	// 3. Normal file that will later be deleted (missing file degradation)
	vanishingPayload := "initial line\nadded before deletion\n"

	for rel, data := range map[string][]byte{
		"large.log":        []byte(largePayload),
		"assets/badge.bin": binPayload,
		"notes.txt":        []byte(vanishingPayload),
	} {
		if _, wErr := h.eng.WriteManagedFile(core.ManagedWriteRequest{
			LeaseID:    prep.Lease.LeaseID,
			SegmentID:  forkRes.Segment.SegmentID,
			AttemptID:  task.ActiveAttemptID,
			TargetPath: rel,
			Content:    data,
		}); wErr != nil {
			t.Fatalf("WriteManagedFile(%s): %v", rel, wErr)
		}
	}

	// Submit artifact bundle BEFORE deleting notes.txt so archived diff exists.
	if _, execErr := h.eng.SubmitWorkCopyResult(h.ctx, h.owner, core.SubmitWorkCopyResultRequest{
		LeaseID:   prep.Lease.LeaseID,
		SegmentID: forkRes.Segment.SegmentID,
		AttemptID: task.ActiveAttemptID,
		Summary:   "包含大文件、二进制与普通文本改动",
	}); execErr != nil {
		t.Fatalf("SubmitWorkCopyResult: %v", execErr)
	}

	// Delete notes.txt from live workcopy to simulate missing file.
	if err := os.Remove(filepath.Join(prep.Lease.WorkCopyPath, "notes.txt")); err != nil {
		t.Fatalf("remove notes.txt: %v", err)
	}

	// Mark external tool unavailable to verify graceful fallback while preserving open entry.
	h.launcher.SetAvailable("vscode", false)

	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	snap, err := h.dlv.OpenTaskDeliverables(h.ctx, task.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables: %v", err)
	}
	if !snap.Base.BaseLocated || snap.Base.BaseFingerprint == "" {
		t.Fatalf("expected non-Git BaseFingerprint to locate base, got %+v", snap.Base)
	}

	// A. Large file: not eagerly loaded into OpenedContent, supports bounded on-demand chunk reads.
	largeSess, err := h.dlv.OpenFileDiff(h.ctx, task.ID, 1, "large.log")
	if err != nil {
		t.Fatalf("OpenFileDiff(large.log): %v", err)
	}
	if !largeSess.IsLarge || largeSess.DegradedReason != "large_file" || largeSess.OpenedContent != "" {
		t.Fatalf("expected large-file lazy mode without full eager load, got isLarge=%t reason=%s openedLen=%d",
			largeSess.IsLarge, largeSess.DegradedReason, len(largeSess.OpenedContent))
	}
	chunk1, err := h.dlv.ReadFileSlice(largeSess.DiffSessionID, 0, 16*1024)
	if err != nil {
		t.Fatalf("ReadFileSlice #1: %v", err)
	}
	if !chunk1.HasMore || chunk1.LengthBytes > 16*1024 || chunk1.TotalBytes < 90*1024 {
		t.Fatalf("unexpected chunk1 metadata: %+v", chunk1)
	}
	chunk2, err := h.dlv.ReadFileSlice(largeSess.DiffSessionID, chunk1.NextOffset, 16*1024)
	if err != nil {
		t.Fatalf("ReadFileSlice #2: %v", err)
	}
	if chunk2.OffsetBytes != chunk1.NextOffset || len(chunk2.Content) == 0 {
		t.Fatalf("unexpected chunk2 metadata: %+v", chunk2)
	}

	// B. Binary file: cleanly marked binary, text slice refused, open-in-original-tool preserved.
	binSess, err := h.dlv.OpenFileDiff(h.ctx, task.ID, 1, "assets/badge.bin")
	if err != nil {
		t.Fatalf("OpenFileDiff(badge.bin): %v", err)
	}
	if !binSess.IsBinary || binSess.DegradedReason != "binary_file" {
		t.Fatalf("expected binary degradation, got %+v", binSess)
	}
	if _, err := h.dlv.ReadFileSlice(binSess.DiffSessionID, 0, 1024); !errors.Is(err, ErrDeliverableBinaryFile) {
		t.Fatalf("expected ErrDeliverableBinaryFile on binary slice read, got %v", err)
	}

	// C. Missing file: panel stays intact, archived diff still visible, live slice reports missing cleanly.
	missSess, err := h.dlv.OpenFileDiff(h.ctx, task.ID, 1, "notes.txt")
	if err != nil {
		t.Fatalf("OpenFileDiff(notes.txt): %v", err)
	}
	if !missSess.IsMissing || missSess.DegradedReason != "file_missing" {
		t.Fatalf("expected missing file degradation, got %+v", missSess)
	}
	if !strings.Contains(missSess.ArchivedFileDiff, "added before deletion") {
		t.Fatalf("expected archived diff snapshot to remain readable for missing file, got: %q", missSess.ArchivedFileDiff)
	}
	if _, err := h.dlv.ReadFileSlice(missSess.DiffSessionID, 0, 1024); !errors.Is(err, ErrDeliverableFileMissing) {
		t.Fatalf("expected ErrDeliverableFileMissing, got %v", err)
	}

	// D. External tool unavailable -> honest degraded result with copyable path, still rendered in HTML.
	extRes, extErr := h.dlv.OpenInOriginalTool(h.ctx, largeSess.DiffSessionID, "vscode", 12)
	if !errors.Is(extErr, ErrExternalToolUnavailable) || !extRes.Degraded || extRes.Opened || extRes.CopyablePath == "" {
		t.Fatalf("expected honest unavailable external tool fallback, got res=%+v err=%v", extRes, extErr)
	}
	if !strings.Contains(h.latestKanbanHTML(), "在原工具打开") {
		t.Fatalf("expected '在原工具打开' entry preserved in HTML even when unavailable")
	}

	// E. When external tool becomes available -> opens authorized file cleanly.
	h.launcher.SetAvailable("vscode", true)
	extOK, err := h.dlv.OpenInOriginalTool(h.ctx, largeSess.DiffSessionID, "vscode", 42)
	if err != nil || !extOK.Opened || extOK.Line != 42 {
		t.Fatalf("expected external tool open to succeed once available, got res=%+v err=%v", extOK, err)
	}
	if len(h.launcher.OpenCalls()) != 1 {
		t.Fatalf("expected 1 launcher open call, got %v", h.launcher.OpenCalls())
	}

	// F. Path traversal outside task workcopy must be blocked fail-closed.
	outsideFile := filepath.Join(t.TempDir(), "secret-outside.txt")
	_ = os.WriteFile(outsideFile, []byte("top-secret"), 0o644)
	h.dlv.mu.Lock()
	h.dlv.diffSessions[largeSess.DiffSessionID].LivePath = outsideFile
	h.dlv.mu.Unlock()
	if _, err := h.dlv.OpenInOriginalTool(h.ctx, largeSess.DiffSessionID, "vscode", 1); !errors.Is(err, ErrDeliverablePathOutOfScope) {
		t.Fatalf("expected ErrDeliverablePathOutOfScope for escaped path, got %v", err)
	}
}

// --- Test 6: V4-01 Concurrent file mutation & stale write-back protection ---

func TestP401_V401_ConcurrentFileMutationAndStaleWriteBackProtection(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"过期写回与并发变化保护",
		[]string{"冲突时不得覆盖现稿"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 10\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "ok"}},
		"v1 产物",
	)

	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	sess, err := h.dlv.OpenFileDiff(h.ctx, seeded.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff: %v", err)
	}
	refBeforeMutation, err := h.dlv.FreezeDiffRef("req-before-edit", sess.DiffSessionID, "L3", "TimeoutSeconds = 10")
	if err != nil {
		t.Fatalf("FreezeDiffRef: %v", err)
	}

	// Simulate file continuing to change on disk (master's live edit / current draft).
	masterCurrentDraft := "package app\n\n// 主人现稿：手工微调\nconst TimeoutSeconds = 18\nconst MaxRetries = 2\n"
	if err := os.WriteFile(sess.LivePath, []byte(masterCurrentDraft), 0o644); err != nil {
		t.Fatalf("simulate concurrent disk edit: %v", err)
	}

	// 1. Freshness check detects mutation and produces old-vs-new diff.
	fresh, err := h.dlv.CheckDiffFreshness(sess.DiffSessionID)
	if err != nil {
		t.Fatalf("CheckDiffFreshness: %v", err)
	}
	if fresh.Fresh || !fresh.DiskFileChanged || !fresh.CurrentDraftPreserved {
		t.Fatalf("expected disk drift detected with draft preserved, got %+v", fresh)
	}
	if !strings.Contains(fresh.OldVsNewDiff, "-const TimeoutSeconds = 10") || !strings.Contains(fresh.OldVsNewDiff, "+const TimeoutSeconds = 18") {
		t.Fatalf("expected clear old-vs-new diff, got:\n%s", fresh.OldVsNewDiff)
	}

	// 2. Attempt stale write-back against the opened v1 hash -> MUST refuse, preserve draft, and return both diffs!
	staleRes, wbErr := h.dlv.AttemptDiffWriteBack(h.ctx, DiffWriteBackRequest{
		DiffSessionID:           sess.DiffSessionID,
		ExpectedArtifactVersion: 1,
		ExpectedFileSHA256:      sess.OpenedSHA256,
		ProposedContent:         "package app\n\nconst TimeoutSeconds = 5\nconst MaxRetries = 2\n",
		Reason:                  "过期写回测试",
	})
	if !errors.Is(wbErr, ErrDiffWriteConflict) {
		t.Fatalf("expected ErrDiffWriteConflict, got %v", wbErr)
	}
	if staleRes.Applied || staleRes.Status != CollabStatusConflict || !staleRes.CurrentDraftPreserved {
		t.Fatalf("expected conflict preserving current draft, got %+v", staleRes)
	}
	if staleRes.ConflictReason != "file_mutated_since_open" || staleRes.ConflictID == "" {
		t.Fatalf("unexpected conflict metadata: %+v", staleRes)
	}
	if !strings.Contains(staleRes.OldVsNewDiff, "+const TimeoutSeconds = 18") ||
		!strings.Contains(staleRes.CurrentVsProposedDiff, "+const TimeoutSeconds = 5") {
		t.Fatalf("expected old-vs-new and current-vs-proposed diffs, got:\nOLD_NEW:\n%s\nCUR_PROP:\n%s",
			staleRes.OldVsNewDiff, staleRes.CurrentVsProposedDiff)
	}

	// Verify disk file is byte-for-byte untouched (current draft preserved!).
	diskAfterStale, err := os.ReadFile(sess.LivePath)
	if err != nil {
		t.Fatalf("read disk after stale write-back: %v", err)
	}
	if string(diskAfterStale) != masterCurrentDraft {
		t.Fatalf("CURRENT DRAFT WAS OVERWRITTEN! got=%q want=%q", string(diskAfterStale), masterCurrentDraft)
	}

	// Verify rendered HTML shows the conflict banner and old-vs-new diff.
	renderedConflict := h.latestKanbanHTML()
	if !strings.Contains(renderedConflict, "已保留当前现稿") || !strings.Contains(renderedConflict, `data-old-vs-new="true"`) {
		t.Fatalf("expected conflict banner & old-vs-new diff in rendered HTML")
	}

	// 3. Archive a v2 artifact, then verify stale artifact version write-back is also rejected even with current hash.
	bundleV2, execErr := h.eng.SubmitWorkCopyResult(h.ctx, h.owner, core.SubmitWorkCopyResultRequest{
		LeaseID:   seeded.Lease.LeaseID,
		SegmentID: seeded.Task.SegmentID,
		AttemptID: seeded.Task.ActiveAttemptID,
		Summary:   "v2 归档包含主人现稿",
	})
	if execErr != nil || bundleV2.ArtifactVersion != 2 {
		t.Fatalf("SubmitWorkCopyResult(v2): err=%v v=%d", execErr, bundleV2.ArtifactVersion)
	}
	staleVerRes, verErr := h.dlv.AttemptDiffWriteBack(h.ctx, DiffWriteBackRequest{
		DiffSessionID:           sess.DiffSessionID,
		ExpectedArtifactVersion: 1, // stale!
		ExpectedFileSHA256:      fresh.CurrentSHA256,
		ProposedContent:         "package app\n\nconst TimeoutSeconds = 7\n",
	})
	if !errors.Is(verErr, ErrDiffWriteConflict) || staleVerRes.ConflictReason != "stale_artifact_version" || !staleVerRes.CurrentDraftPreserved {
		t.Fatalf("expected stale_artifact_version conflict, got res=%+v err=%v", staleVerRes, verErr)
	}

	// 4. Relocate explicitly to latest v2 -> does NOT mutate earlier frozen ref, and fresh write-back now succeeds.
	relocated, err := h.dlv.RelocateDiffToLatest(h.ctx, sess.DiffSessionID)
	if err != nil {
		t.Fatalf("RelocateDiffToLatest: %v", err)
	}
	if relocated.ArtifactVersion != 2 || relocated.OpenedSHA256 != fresh.CurrentSHA256 {
		t.Fatalf("unexpected relocated session: %+v", relocated)
	}
	// Earlier frozen ref STILL points to v1!
	qOld, err := h.dlv.ResolveDiffQuestion(refBeforeMutation.RequestID, "核对旧引用")
	if err != nil || qOld.Ref.ArtifactVersion != 1 {
		t.Fatalf("relocate must never retroactively mutate earlier frozen ref: err=%v ref=%+v", err, qOld.Ref)
	}

	approvedUpdate := "package app\n\n// 已核对 v2 后获准更新\nconst TimeoutSeconds = 22\nconst MaxRetries = 2\n"
	okRes, err := h.dlv.AttemptDiffWriteBack(h.ctx, DiffWriteBackRequest{
		DiffSessionID:           relocated.DiffSessionID,
		ExpectedArtifactVersion: 2,
		ExpectedFileSHA256:      relocated.OpenedSHA256,
		ProposedContent:         approvedUpdate,
		Reason:                  "核对最新版后应用修改",
	})
	if err != nil || !okRes.Applied || okRes.Status != CollabStatusSaved {
		t.Fatalf("expected fresh write-back to succeed after relocate, got res=%+v err=%v", okRes, err)
	}
	diskFinal, _ := os.ReadFile(relocated.LivePath)
	if string(diskFinal) != approvedUpdate {
		t.Fatalf("expected approved update on disk, got %q", string(diskFinal))
	}
}

// --- Test 7: V4-01 Narrow screen, keyboard, focus return positions, sanitized HTML/PNG & D158 boundary ---

func TestP401_V401_NarrowScreenKeyboardFocusReturnPositionsAndSanitizedEvidence(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"窄屏键盘焦点与脱敏证据验收",
		[]string{"窄屏返回对话保留草稿与焦点", "返回看板保留选中卡片与滚动"},
		map[string]string{
			"config.go":  "package app\n\nconst TimeoutSeconds = 16\nconst MaxRetries = 2\n",
			"handler.go": "package app\n\nfunc Handle() string {\n\treturn \"narrow-ok\"\n}\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: false, ExitCode: 1, Summary: "fail sample"}},
		"窄屏与键盘验证任务",
	)

	// 1. Configure narrow single-column viewport (460x780) & save chat return position.
	h.dlv.SetViewport(460, 780)
	h.dlv.SaveChatReturnPosition(18, false, "请先保留原有超时配置", true)

	// 2. Open Kanban, set local filter draft, scroll to Y=140, and select the task card.
	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	if err := h.kanban.RecordLocalEdit("timeout"); err != nil {
		t.Fatalf("RecordLocalEdit: %v", err)
	}
	if err := h.sidebar.SetPanelScroll(KanbanAppID, 140); err != nil {
		t.Fatalf("SetPanelScroll: %v", err)
	}
	if _, err := h.kanban.SelectCard(seeded.Task.ID); err != nil {
		t.Fatalf("SelectCard: %v", err)
	}

	// 3. Open deliverables & first file diff (reusing Kanban side WebView in narrow mode).
	sess, err := h.dlv.OpenFileDiff(h.ctx, seeded.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff: %v", err)
	}
	nav := h.dlv.NavigationState()
	if !nav.NarrowMode || !nav.NarrowShowingSide || nav.SubView != "deliverables" {
		t.Fatalf("expected narrow deliverables overlay active, got %+v", nav)
	}

	// 4. Exercise keyboard shortcuts: Tab / Shift+Tab focus ring, j/k file switch, ] slice page.
	tab1 := h.dlv.HandleKeyboardShortcut(h.ctx, "Tab", false)
	tab2 := h.dlv.HandleKeyboardShortcut(h.ctx, "Tab", false)
	shiftTab := h.dlv.HandleKeyboardShortcut(h.ctx, "Tab", true)
	if !tab1.Handled || !tab2.Handled || !shiftTab.Handled || shiftTab.FocusedAfter != tab1.FocusedAfter {
		t.Fatalf("Tab/Shift+Tab focus cycle broken: tab1=%+v tab2=%+v back=%+v", tab1, tab2, shiftTab)
	}

	navNext := h.dlv.HandleKeyboardShortcut(h.ctx, "j", false)
	if !navNext.Handled || navNext.ActiveFileAfter != "handler.go" {
		t.Fatalf("expected 'j' to switch to handler.go, got %+v", navNext)
	}
	navPrev := h.dlv.HandleKeyboardShortcut(h.ctx, "k", false)
	if !navPrev.Handled || navPrev.ActiveFileAfter != "config.go" {
		t.Fatalf("expected 'k' to switch back to config.go, got %+v", navPrev)
	}
	pageNext := h.dlv.HandleKeyboardShortcut(h.ctx, "]", false)
	if !pageNext.Handled {
		t.Fatalf("expected ']' diff slice navigation handled")
	}

	// 5. Capture sanitized offline HTML + real PNG screenshots at narrow (460x780) and wide (920x780).
	evDir := t.TempDir()
	narrowPNG := filepath.Join(evDir, "p401-narrow-460x780.png")
	evNarrow, err := h.dlv.CaptureSanitizedDeliverablesEvidence(narrowPNG)
	if err != nil {
		t.Fatalf("CaptureSanitizedDeliverablesEvidence(narrow): %v", err)
	}
	assertValidPNGDimensions(t, narrowPNG, 460, 780)
	if evNarrow.PNGBytes == 0 || !evNarrow.NarrowMode || len(evNarrow.Trace) == 0 {
		t.Fatalf("incomplete narrow sanitized evidence: %+v", evNarrow)
	}
	if len(evNarrow.Boundary.PendingRealTest) == 0 || !strings.Contains(strings.Join(evNarrow.Boundary.PendingRealTest, "\n"), "待实测") {
		t.Fatalf("expected explicit D158 待实测 boundary notes, got %+v", evNarrow.Boundary)
	}

	// Verify sanitization strips Windows/Unix user paths, bearer tokens, and secrets.
	dirty := `path=C:\Users\alice\secret\repo /home/bob/work Bearer supersecrettoken123 api_key=sk-1234567890`
	clean := SanitizeDeliverablesEvidenceText(dirty)
	if strings.Contains(clean, "alice") || strings.Contains(clean, "bob") ||
		strings.Contains(clean, "supersecrettoken123") || strings.Contains(clean, "sk-1234567890") {
		t.Fatalf("sanitization failed to redact sensitive fields: %q", clean)
	}

	// Also render wide split-pane (920x780) offline PNG evidence.
	h.dlv.SetViewport(920, 780)
	widePNG := filepath.Join(evDir, "p401-wide-920x780.png")
	if _, err := h.dlv.CaptureSanitizedDeliverablesEvidence(widePNG); err != nil {
		t.Fatalf("CaptureSanitizedDeliverablesEvidence(wide): %v", err)
	}
	assertValidPNGDimensions(t, widePNG, 920, 780)

	// Return back to narrow mode and test Escape -> Kanban cards -> Escape -> Chat return positions!
	h.dlv.SetViewport(460, 780)
	esc1 := h.dlv.HandleKeyboardShortcut(h.ctx, "Escape", false)
	if !esc1.Handled || !esc1.ReturnedToCards || esc1.SubViewAfter != "cards" || esc1.FocusedAfter != "card-"+seeded.Task.ID {
		t.Fatalf("1st Escape should return to focused Kanban card, got %+v", esc1)
	}
	if h.kanban.SelectedTaskID() != seeded.Task.ID {
		t.Fatalf("Kanban selected task not restored: got %s want %s", h.kanban.SelectedTaskID(), seeded.Task.ID)
	}
	sbAfterCards := h.sidebar.Snapshot()
	if sbAfterCards.ActivePanel == nil || sbAfterCards.ActivePanel.ScrollY != 140 || sbAfterCards.ActivePanel.LocalDraft != "timeout" {
		t.Fatalf("Kanban scroll/filter return state not restored: %+v", sbAfterCards.ActivePanel)
	}

	esc2 := h.dlv.HandleKeyboardShortcut(h.ctx, "Escape", false)
	if !esc2.Handled || !esc2.ReturnedToChat || esc2.FocusedAfter != "chat-composer" {
		t.Fatalf("2nd Escape in narrow mode should return to chat composer, got %+v", esc2)
	}
	if h.sidebar.Snapshot().NarrowShowingSide {
		t.Fatalf("narrow side overlay should hide after returning to chat")
	}
	h.state.mu.Lock()
	chatRow := h.state.chatScrollSavedRow
	chatDraft := h.state.chatInput
	restoreFocus := h.state.restoreComposerFocus
	restoreScroll := h.state.restoreChatScrollPending
	h.state.mu.Unlock()
	if chatRow != 18 || chatDraft != "请先保留原有超时配置" || !restoreFocus || !restoreScroll {
		t.Fatalf("chat return position not restored: row=%d draft=%q focus=%t scrollPending=%t",
			chatRow, chatDraft, restoreFocus, restoreScroll)
	}
	// Open diff session remains addressable if user returns to side pane.
	if _, ok := h.dlv.DiffSession(sess.DiffSessionID); !ok {
		t.Fatalf("open diff session should remain addressable after returning to chat")
	}
}

// --- Test 8: Desktop runtime wiring (system-board, dorothyKanban.Dispatch, composer diff ref) ---

func TestP401_DesktopRuntimeWiring_SystemBoardAndComposerDiffRef(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"桌面端联调测试任务",
		[]string{"点击卡片打开交付物与差异", "主对话自动绑定当前差异版本"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 15\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: true, ExitCode: 0, Summary: "ok"}},
		"桌面联调 v1",
	)

	// Verify KanbanApp is canonically on system-board and renders open_deliverables entry on cards.
	if h.kanban.AppID() != SystemAppBoardID || h.kanban.AppID() != KanbanAppID {
		t.Fatalf("expected canonical system-board ID, got %q", h.kanban.AppID())
	}
	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	cardHTML := h.latestKanbanHTML()
	if !strings.Contains(cardHTML, `data-kanban-action="open_deliverables"`) || !strings.Contains(cardHTML, "差异与交付物") {
		t.Fatalf("expected Kanban card HTML to expose open_deliverables entry")
	}

	// Open file diff and verify live binding metadata & in-place DOM patch hooks without leaking ChannelToken.
	binding, ok := h.sidebar.BindingFor(KanbanAppID)
	if !ok {
		t.Fatalf("expected live Kanban binding")
	}
	sess, err := h.dlv.OpenFileDiff(h.ctx, seeded.Task.ID, 1, "config.go")
	if err != nil {
		t.Fatalf("OpenFileDiff: %v", err)
	}
	dlvHTML := h.latestKanbanHTML()
	if !strings.Contains(dlvHTML, `data-system-app="system-board"`) ||
		!strings.Contains(dlvHTML, `data-offline="true"`) ||
		!strings.Contains(dlvHTML, fmt.Sprintf(`data-view-id="%s"`, binding.ViewID)) ||
		!strings.Contains(dlvHTML, `id="doro-app-root"`) ||
		!strings.Contains(dlvHTML, `window.__dorothySystemApplyUpdate`) ||
		!strings.Contains(dlvHTML, `dorothyKanban.Dispatch`) {
		t.Fatalf("deliverables HTML missing desktop runtime bootstrap/in-place patch hooks")
	}
	if binding.ChannelToken != "" && strings.Contains(dlvHTML, binding.ChannelToken) {
		t.Fatalf("SECURITY: deliverables HTML must never expose secret ChannelToken")
	}

	// Verify desktop composer SubmitComposerDraft automatically binds the active diff reference!
	cmd, submitted, err := h.state.SubmitComposerDraft("这里的 15 秒超时可以改成可配置吗？")
	if err != nil || !submitted {
		t.Fatalf("SubmitComposerDraft: submitted=%t err=%v", submitted, err)
	}
	if !strings.Contains(cmd.Text, "[差异引用 task_id="+seeded.Task.ID) ||
		!strings.Contains(cmd.Text, "artifact=v1") ||
		!strings.Contains(cmd.Text, "file=config.go") {
		t.Fatalf("desktop composer did not attach version-bound diff reference: %q", cmd.Text)
	}
	if sess.DiffSessionID == "" {
		t.Fatalf("expected non-empty diff session ID")
	}
}

// --- Test 9: Gemini App review regressions (tabpanel ARIA/hidden, Basic/short/JSON-escaped + NavState/Trace sanitization, cache invalidation) ---

func TestP401_ReviewRegressions_GeminiApp(t *testing.T) {
	h := newP401Harness(t, nil)

	seeded := h.seedGitTaskWithArtifact(
		"审查加固回归测试",
		[]string{"验证 tabpanel 语义隐藏", "验证证据全字段脱敏与缓存失效"},
		map[string]string{
			"config.go": "package app\n\nconst TimeoutSeconds = 15\nconst MaxRetries = 2\n",
		},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: false, ExitCode: 1, Summary: "check fail"}},
		"v1 审查加固样本",
	)

	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	if _, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false); err != nil {
		t.Fatalf("OpenTaskDeliverables: %v", err)
	}

	// 1. Verify tab-scoped role="tabpanel" + hidden toggling across summary / diff / checks / artifacts.
	if err := h.dlv.SwitchTab("checks"); err != nil {
		t.Fatalf("SwitchTab(checks): %v", err)
	}
	checksHTML := h.latestKanbanHTML()
	if !strings.Contains(checksHTML, `id="tab-checks" type="button" role="tab" aria-selected="true" aria-controls="panel-checks"`) ||
		!strings.Contains(checksHTML, `id="panel-files" role="tabpanel" aria-labelledby="tab-diff" class="card" data-section="files" hidden`) ||
		!strings.Contains(checksHTML, `id="panel-checks" role="tabpanel" aria-labelledby="tab-checks" class="card" data-section="checks">`) ||
		!strings.Contains(checksHTML, `id="panel-artifacts" role="tabpanel" aria-labelledby="tab-artifacts" class="card" data-section="artifacts" hidden`) {
		t.Fatalf("checks tab did not wire role=tabpanel and hidden attributes cleanly")
	}

	if err := h.dlv.SwitchTab("summary"); err != nil {
		t.Fatalf("SwitchTab(summary): %v", err)
	}
	summaryHTML := h.latestKanbanHTML()
	if strings.Contains(summaryHTML, `data-section="files" hidden`) ||
		strings.Contains(summaryHTML, `data-section="checks" hidden`) ||
		strings.Contains(summaryHTML, `data-section="artifacts" hidden`) {
		t.Fatalf("summary overview tab should reveal all three tabpanels")
	}

	// 2. Verify Basic auth, short (<6 char) secrets, JSON-escaped secrets, and NavState + Trace sanitization.
	dirtyCases := []struct {
		name     string
		input    string
		forbid   []string
		preserve []string
	}{
		{
			name:     "basic_and_short_bearer",
			input:    "Authorization: Basic dXNlcjpwYXNz Bearer ab1",
			forbid:   []string{"dXNlcjpwYXNz", "ab1"},
			preserve: []string{"Basic <REDACTED>", "Bearer <REDACTED>"},
		},
		{
			name:     "short_kv_secrets",
			input:    "token=abc password: 1234 api_key=x",
			forbid:   []string{"abc", "1234", "=x"},
			preserve: []string{"token=<REDACTED>", "password:<REDACTED>", "api_key=<REDACTED>"},
		},
		{
			name:     "json_and_json_escaped_secrets",
			input:    `{"token":"s1","other":"keep"} {\"password\":\"p\\\"1\",\"safe\":\"ok\"}`,
			forbid:   []string{"\"s1\"", `p\"1`},
			preserve: []string{`"other":"keep"`, `\"safe\":\"ok\"`, `<REDACTED>`},
		},
	}
	for _, tc := range dirtyCases {
		clean := SanitizeDeliverablesEvidenceText(tc.input)
		for _, bad := range tc.forbid {
			if strings.Contains(clean, bad) {
				t.Fatalf("[%s] leaked %q in sanitized output: %q", tc.name, bad, clean)
			}
		}
		for _, keep := range tc.preserve {
			if !strings.Contains(clean, keep) {
				t.Fatalf("[%s] expected %q preserved in sanitized output: %q", tc.name, keep, clean)
			}
		}
	}

	// Inject sensitive path + Basic header into NavState and Trace, then verify CaptureSanitizedDeliverablesEvidence cleans both!
	h.dlv.SaveChatReturnPosition(5, false, `check C:\Users\alice\repo Basic dXNlcjpwYXNz`, true)
	h.dlv.mu.Lock()
	h.dlv.nav.KanbanReturn.KanbanFilterDraft = `/home/bob/secret token=xyz`
	h.dlv.recordTraceLocked("test_trace", `path=C:\Users\alice\work {"secret":"s1"}`)
	h.dlv.mu.Unlock()

	ev, err := h.dlv.CaptureSanitizedDeliverablesEvidence("")
	if err != nil {
		t.Fatalf("CaptureSanitizedDeliverablesEvidence: %v", err)
	}
	if strings.Contains(ev.NavState.ChatReturn.ChatDraft, "alice") ||
		strings.Contains(ev.NavState.ChatReturn.ChatDraft, "dXNlcjpwYXNz") ||
		strings.Contains(ev.NavState.KanbanReturn.KanbanFilterDraft, "bob") ||
		strings.Contains(ev.NavState.KanbanReturn.KanbanFilterDraft, "xyz") {
		t.Fatalf("NavState leaked sensitive path/secret: %+v", ev.NavState)
	}
	for _, tr := range ev.Trace {
		if strings.Contains(tr.Note, "alice") || strings.Contains(tr.Note, `"s1"`) {
			t.Fatalf("Trace leaked sensitive path/secret: %+v", tr)
		}
	}

	// 3. Verify InvalidateTaskCache forces fresh archive reload while keeping TaskExecutionsTriggered == 0.
	readsBefore := h.dlv.Metrics().ArtifactStoreReads
	h.dlv.InvalidateTaskCache(seeded.Task.ID)
	reloaded, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, 0, false)
	if err != nil {
		t.Fatalf("OpenTaskDeliverables after InvalidateTaskCache: %v", err)
	}
	if reloaded.FromCache || h.dlv.Metrics().ArtifactStoreReads != readsBefore+1 || h.dlv.Metrics().TaskExecutionsTriggered != 0 {
		t.Fatalf("expected fresh archive read after InvalidateTaskCache with 0 executions, fromCache=%t metrics=%+v",
			reloaded.FromCache, h.dlv.Metrics())
	}
}

func assertValidPNGDimensions(t *testing.T, path string, wantW, wantH int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read PNG %s: %v", path, err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode PNG %s: %v", path, err)
	}
	if cfg.Width != wantW || cfg.Height != wantH {
		t.Fatalf("PNG %s dimensions = %dx%d, want %dx%d", path, cfg.Width, cfg.Height, wantW, wantH)
	}
}
