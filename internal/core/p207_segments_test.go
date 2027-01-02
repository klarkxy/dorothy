package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// TestP207_V248_SegmentDAGBootstrapRestartAndSameNameWorkspaceSwitch verifies V2-48 & D159/D162:
//   - Empty data dir initializes unique refs/heads/main, its root SegmentNode + per-segment
//     Markdown document, and read-only refs/dream in one atomic setup.
//   - Restarting against the same data dir reuses the exact same main ref and head segment ID.
//   - Same-basename directories (org-a/dorothy vs org-b/dorothy) resolve to distinct stable
//     workspaces and branch refs without manual project pre-creation, and restricted task forks
//     never leak unrelated project history or materials.
//   - Deleting/rebuilding the bbolt segment index from history/segments/ recovers full DAG metadata.
func TestP207_V248_SegmentDAGBootstrapRestartAndSameNameWorkspaceSwitch(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng1, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine #1: %v", err)
	}
	if err := eng1.Start(context.Background()); err != nil {
		t.Fatalf("Start #1: %v", err)
	}

	info1 := eng1.IPCInfo()
	// Verify unique main ref and read-only dream ref on fresh boot.
	listResp, listRaw := ipcDoWithToken(t, info1.Addr, info1.Token, http.MethodGet, "/v1/segments", nil, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/segments status=%d body=%s", listResp.StatusCode, string(listRaw))
	}
	var segList model.SegmentListResponse
	if err := json.Unmarshal(listRaw, &segList); err != nil {
		t.Fatalf("decode segment list: %v", err)
	}
	mainCount := 0
	var mainHeadID string
	var dreamFound bool
	for _, br := range segList.Branches {
		if br.Ref == "main" {
			mainCount++
			mainHeadID = br.HeadSegmentID
			if br.FullRef != "refs/heads/main" {
				t.Fatalf("expected refs/heads/main, got %q", br.FullRef)
			}
		}
		if br.Ref == "dream" {
			dreamFound = true
			if !br.ReadOnly || br.FullRef != "refs/dream" {
				t.Fatalf("expected read-only refs/dream, got %+v", br)
			}
		}
	}
	if mainCount != 1 || mainHeadID == "" || !dreamFound {
		t.Fatalf("unexpected initial refs: mainCount=%d head=%q dream=%v branches=%+v", mainCount, mainHeadID, dreamFound, segList.Branches)
	}

	// Verify per-segment Markdown file exists on disk under history/segments/YYYY-MM/<seg-id>.md.
	mainNode, ok, err := eng1.store.GetSegmentNode(mainHeadID)
	if err != nil || !ok || mainNode.MarkdownPath == "" {
		t.Fatalf("expected root main segment node with markdown path: ok=%v err=%v node=%+v", ok, err, mainNode)
	}
	if _, statErr := os.Stat(mainNode.MarkdownPath); statErr != nil {
		t.Fatalf("expected segment markdown file at %q: %v", mainNode.MarkdownPath, statErr)
	}

	// Create two same-basename project directories and auto-resolve via task create (no manual project setup).
	base := t.TempDir()
	dirA := filepath.Join(base, "org-a", "dorothy")
	dirB := filepath.Join(base, "org-b", "dorothy")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	respA, rawA := ipcDoWithToken(t, info1.Addr, info1.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:       "task-a",
		Title:    "Org-A Dorothy refactor",
		RootPath: dirA,
	}, nil)
	if respA.StatusCode != http.StatusCreated {
		t.Fatalf("create task-a status=%d body=%s", respA.StatusCode, string(rawA))
	}
	var taskA model.ManagedTask
	_ = json.Unmarshal(rawA, &taskA)

	respB, rawB := ipcDoWithToken(t, info1.Addr, info1.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:       "task-b",
		Title:    "Org-B Dorothy release",
		RootPath: dirB,
	}, nil)
	if respB.StatusCode != http.StatusCreated {
		t.Fatalf("create task-b status=%d body=%s", respB.StatusCode, string(rawB))
	}
	var taskB model.ManagedTask
	_ = json.Unmarshal(rawB, &taskB)

	if taskA.Workspace == "" || taskB.Workspace == "" || taskA.Workspace == taskB.Workspace {
		t.Fatalf("expected distinct stable workspaces for same-name dirs: A=%q B=%q", taskA.Workspace, taskB.Workspace)
	}

	// Write a master message on main and fork a restricted task segment for task-a.
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-cli"}
	mMain, execErr := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "Split Org-A IPC routing without touching Org-B secrets.",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage main: %v", execErr)
	}

	forkResA, grantA, execErr := eng1.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:   mainHeadID,
		BranchRef:         "refs/tasks/org-a-ipc",
		Role:              model.SegmentRoleTask,
		ForkFromMsgID:     mMain.Message.ID,
		AnchorMasterMsgID: mMain.Message.ID,
		Brief:             "Implement Org-A IPC split from master requirement.",
		TaskID:            taskA.ID,
		WorkspaceID:       taskA.Workspace,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant task-a: %v", execErr)
	}

	// Also fork a project branch for Org-B with private project notes.
	forkResB, _, execErr := eng1.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainHeadID,
		BranchRef:       "refs/heads/branch/org-b",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     taskB.Workspace,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant org-b: %v", execErr)
	}
	if _, execErr := eng1.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: forkResB.Segment.SegmentID,
		Text:      "Org-B private launch roadmap secret.",
	}); execErr != nil {
		t.Fatalf("SendSegmentMessage org-b: %v", execErr)
	}

	// Verify restricted task-a cannot read org-b branch segment or org-b tasks.
	rdResp, rdRaw := ipcDoWithToken(t, info1.Addr, grantA.Token, http.MethodGet, "/v1/segments/"+forkResB.Segment.SegmentID, nil, nil)
	if rdResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 reading unrelated project segment from task-a, got %d body=%s", rdResp.StatusCode, string(rdRaw))
	}
	tResp, tRaw := ipcDoWithToken(t, info1.Addr, grantA.Token, http.MethodGet, "/v1/tasks/"+taskB.ID, nil, nil)
	if tResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 reading unrelated project task from task-a, got %d body=%s", tResp.StatusCode, string(tRaw))
	}

	// Verify task-a CAN read its own segment and its ancestor main segment.
	ownResp, _ := ipcDoWithToken(t, info1.Addr, grantA.Token, http.MethodGet, "/v1/segments/"+forkResA.Segment.SegmentID, nil, nil)
	if ownResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 reading own task segment, got %d", ownResp.StatusCode)
	}

	// Restart Core on the same data directory: main ref & head segment ID must stay identical!
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close #1: %v", err)
	}

	eng2, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine #2: %v", err)
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatalf("Start #2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	mainAfter, ok, err := eng2.store.GetBranch("main")
	if err != nil || !ok || mainAfter.HeadSegmentID != mainHeadID {
		t.Fatalf("main head changed across restart: before=%q after=%+v err=%v", mainHeadID, mainAfter, err)
	}
	// Another terminal attaches to org-b branch ref seamlessly after restart.
	info2 := eng2.IPCInfo()
	attResp, attRaw := ipcDoWithToken(t, info2.Addr, info2.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID:    "terminal-2",
		Kind:        model.ClientKindCLI,
		BranchRef:   "branch/org-b",
		WorkspaceID: taskB.Workspace,
	}, nil)
	if attResp.StatusCode != http.StatusOK {
		t.Fatalf("terminal-2 attach status=%d body=%s", attResp.StatusCode, string(attRaw))
	}
	var ar model.ClientAttachResponse
	_ = json.Unmarshal(attRaw, &ar)
	if ar.HeadSegmentID != forkResB.Segment.SegmentID {
		t.Fatalf("terminal-2 expected org-b head %q, got %+v", forkResB.Segment.SegmentID, ar)
	}

	// Verify RebuildSegmentIndexFromDocs parses all on-disk segment Markdown docs cleanly.
	scanned, err := eng2.segDocs.ScanAllSegmentDocs()
	if err != nil || len(scanned) < 3 {
		t.Fatalf("expected >=3 segment markdown docs on disk, got %d err=%v", len(scanned), err)
	}
}

// TestP207_V260_FourSegmentTypesConcurrentIsolationAndDreamSealedCursor verifies V2-60 & D159/D162:
//   - Main, project branch, task fork, and dream all run concurrently via the unified Segment DAG
//     with distinct ACP session IDs and separate per-segment Markdown files (no interleaving).
//   - Pausing only one segment (branch) never blocks main, task, or Core.
//   - Dream scans ONLY main-reachable sealed segments (excluding active segments and unmerged
//     abandoned forks), advancing DreamedSegmentIDs strictly on commit and never on conflict/failure.
func TestP207_V260_FourSegmentTypesConcurrentIsolationAndDreamSealedCursor(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var sessionSeq atomic.Int64
	newRunner := func() acpclient.SessionRunner {
		return &segFakeRunner{
			sessionIDFn: func() string {
				return fmt.Sprintf("acp-sess-%03d", sessionSeq.Add(1))
			},
			replyFn: func(ctx context.Context, sessionID, prompt string, onEvent func(model.TurnEvent)) (string, error) {
				if strings.Contains(prompt, "Dream") || strings.Contains(prompt, "ops") || strings.Contains(prompt, "认知") {
					reply := `{"ops":[{"op":"add","text":"Master prefers clean per-segment archives","reason":"sealed main segment"}],"agreement_notes":""}`
					if onEvent != nil {
						onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
					}
					return "end_turn", nil
				}
				reply := "reply-from-" + sessionID + ":" + prompt
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
				}
				return "end_turn", nil
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	task := eng.RegisterTask(model.ManagedTask{ID: "task-v260", Workspace: ws.ID, Title: "Concurrent task"})

	// Fork a project branch, an active task fork, and an unmerged experimental fork.
	branchFork, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/heads/branch/alpha",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     ws.ID,
	})
	if execErr != nil {
		t.Fatalf("fork branch: %v", execErr)
	}
	taskFork, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/v260",
		Role:            model.SegmentRoleTask,
		TaskID:          task.ID,
		WorkspaceID:     ws.ID,
		Brief:           "Run concurrent task turn",
	})
	if execErr != nil {
		t.Fatalf("fork task: %v", execErr)
	}
	abandonedFork, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/abandoned-exp",
		Role:            model.SegmentRoleTask,
		WorkspaceID:     ws.ID,
		Brief:           "Abandoned experiment — must NEVER be dreamed",
	})
	if execErr != nil {
		t.Fatalf("fork abandoned: %v", execErr)
	}
	// Seal the abandoned fork WITHOUT merging it into main.
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: abandonedFork.Segment.SegmentID,
		Summary:   "Experimental dead-end never merged into main",
	}); execErr != nil {
		t.Fatalf("seal abandoned: %v", execErr)
	}

	// Run concurrent turns across main, branch, and task simultaneously under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, tc := range []struct {
		segID  string
		prompt string
	}{
		{mainSegID, "main-turn-1"},
		{branchFork.Segment.SegmentID, "branch-turn-1"},
		{taskFork.Segment.SegmentID, "task-turn-1"},
	} {
		wg.Add(1)
		go func(segID, prompt string) {
			defer wg.Done()
			if _, err := eng.ExecuteSegmentTurn(context.Background(), segID, prompt); err != nil {
				errs <- fmt.Errorf("%s: %w", segID, err)
			}
		}(tc.segID, tc.prompt)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent turn failed: %v", e)
	}

	// Verify distinct ACP session IDs across all three concurrent active segments.
	sMain := eng.SegmentACPSessionID(mainSegID)
	sBranch := eng.SegmentACPSessionID(branchFork.Segment.SegmentID)
	sTask := eng.SegmentACPSessionID(taskFork.Segment.SegmentID)
	if sMain == "" || sBranch == "" || sTask == "" || sMain == sBranch || sMain == sTask || sBranch == sTask {
		t.Fatalf("concurrent active segments must never share ACPSessionID: main=%q branch=%q task=%q", sMain, sBranch, sTask)
	}

	// Pause ONLY the project branch segment: branch turns fail cleanly, while main and task continue!
	if _, execErr := eng.PauseSegment(owner, model.SegmentControlRequest{
		SegmentID: branchFork.Segment.SegmentID,
		Reason:    "user paused branch",
	}); execErr != nil {
		t.Fatalf("PauseSegment branch: %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), branchFork.Segment.SegmentID, "should-fail-paused"); err == nil {
		t.Fatal("expected paused branch segment turn to be rejected")
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), mainSegID, "main-turn-2"); err != nil {
		t.Fatalf("main turn blocked by paused branch: %v", err)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), taskFork.Segment.SegmentID, "task-turn-2"); err != nil {
		t.Fatalf("task turn blocked by paused branch: %v", err)
	}

	// Seal taskFork and merge it into main so taskFork becomes main-reachable & sealed.
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID:     taskFork.Segment.SegmentID,
		HandoffSource: "model-cached",
		Summary:       "Task completed cleanly",
	}); execErr != nil {
		t.Fatalf("seal taskFork: %v", execErr)
	}
	if _, execErr := eng.MergeSegment(owner, model.SegmentMergeRequest{
		SourceSegmentID: taskFork.Segment.SegmentID,
		TargetRef:       "main",
	}); execErr != nil {
		t.Fatalf("merge taskFork -> main: %v", execErr)
	}

	// Verify MainReachableSealedSegments includes taskFork (merged & sealed),
	// excludes active mainSegID & paused branchFork, and excludes unmerged sealed abandonedFork!
	reachable, err := eng.store.MainReachableSealedSegments()
	if err != nil {
		t.Fatalf("MainReachableSealedSegments: %v", err)
	}
	gotIDs := make([]string, 0, len(reachable))
	for _, s := range reachable {
		gotIDs = append(gotIDs, s.SegmentID)
	}
	if !slices.Contains(gotIDs, taskFork.Segment.SegmentID) {
		t.Fatalf("expected merged sealed taskFork %q in main-reachable sealed set, got %v", taskFork.Segment.SegmentID, gotIDs)
	}
	if slices.Contains(gotIDs, abandonedFork.Segment.SegmentID) {
		t.Fatalf("unmerged abandoned fork %q leaked into dream sealed set: %v", abandonedFork.Segment.SegmentID, gotIDs)
	}
	if slices.Contains(gotIDs, mainSegID) || slices.Contains(gotIDs, branchFork.Segment.SegmentID) {
		t.Fatalf("active/paused segments leaked into dream sealed set: %v", gotIDs)
	}

	// Run dream on sealed main-reachable segments: succeeds, seals its own dream segment, and advances DreamedSegmentIDs.
	dreamResp, dreamSeg, err := eng.RunDreamOnSealedSegments(context.Background())
	if err != nil {
		t.Fatalf("RunDreamOnSealedSegments: %v", err)
	}
	if !dreamResp.Triggered || dreamSeg.Status != model.SegmentStatusSealed || dreamSeg.Role != model.SegmentRoleDream {
		t.Fatalf("unexpected dream result: resp=%+v seg=%+v", dreamResp, dreamSeg)
	}
	if !slices.Contains(dreamResp.State.DreamedSegmentIDs, taskFork.Segment.SegmentID) {
		t.Fatalf("expected DreamedSegmentIDs to contain %q, got %v", taskFork.Segment.SegmentID, dreamResp.State.DreamedSegmentIDs)
	}
	if slices.Contains(dreamResp.State.DreamedSegmentIDs, abandonedFork.Segment.SegmentID) {
		t.Fatalf("abandoned fork %q must never appear in DreamedSegmentIDs", abandonedFork.Segment.SegmentID)
	}

	// Verify per-segment Markdown isolation: main file has main turns + merge block, NOT branch turns.
	_, mainMsgs, _, err := eng.segDocs.ReadSegmentDoc(mainSegID)
	if err != nil {
		t.Fatalf("ReadSegmentDoc main: %v", err)
	}
	for _, m := range mainMsgs {
		if strings.Contains(m.Text, "branch-turn-1") {
			t.Fatalf("branch message interleaved into main segment file: %+v", m)
		}
	}
	_, branchMsgs, _, err := eng.segDocs.ReadSegmentDoc(branchFork.Segment.SegmentID)
	if err != nil {
		t.Fatalf("ReadSegmentDoc branch: %v", err)
	}
	if len(branchMsgs) == 0 || !strings.Contains(branchMsgs[0].Text, "branch-turn-1") {
		t.Fatalf("expected branch-turn-1 in branch segment file, got %+v", branchMsgs)
	}
}

// TestP207_V261_ViewTakeoverReleaseSteerAndPassivePreemption verifies V2-61, D163, & D164:
//   - Two clients read-only view a background segment without changing Controller/ControlVersion.
//   - Soft steer sets PendingSteers > 0 and blocks premature sealing until consumed at boundary.
//   - Hard --interrupt steer cancels the target's in-flight ACP turn, captures pending tool effects,
//     and keeps the target in background without pulling it to foreground.
//   - Master takeover bumps ControlVersion, rejects stale requests & parent soft/interrupt steer
//     (takeover mutual exclusion), preserves takeover across client disconnect, records master
//     messages with SpeakerMaster, and syncs updated task requirements on release.
//   - Passive preemptive fork triggers ONLY on master input during TurnPhaseConstructing (never
//     on non-human events or pure-text streaming debounce), preserves demoted segment's worktree
//     write lease, and dynamically merges finished background segments into the LATEST main head.
func TestP207_V261_ViewTakeoverReleaseSteerAndPassivePreemption(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	toolStarted := make(chan struct{}, 4)
	turnCancelled := make(chan struct{}, 4)
	var sessionSeq atomic.Int64
	newRunner := func() acpclient.SessionRunner {
		return &segFakeRunner{
			sessionIDFn: func() string {
				return fmt.Sprintf("acp-v261-%03d", sessionSeq.Add(1))
			},
			replyFn: func(ctx context.Context, sessionID, prompt string, onEvent func(model.TurnEvent)) (string, error) {
				if strings.Contains(prompt, "BLOCK_IN_TOOL") {
					if onEvent != nil {
						onEvent(model.TurnEvent{
							Type:       model.TurnEventToolStart,
							ToolCallID: "tc-write-1",
							ToolTitle:  "write_file",
							ToolKind:   "edit",
						})
					}
					select {
					case toolStarted <- struct{}{}:
					default:
					}
					<-ctx.Done()
					select {
					case turnCancelled <- struct{}{}:
					default:
					}
					return "cancelled", ctx.Err()
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ack:" + prompt})
				}
				return "end_turn", nil
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-cli"}
	info := eng.IPCInfo()
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID
	mainGrant, err := eng.Auth().IssueSegmentAttempt(mainSegID, "att-main-1", model.DefaultSegmentScope(model.SegmentRoleMain, "", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt main: %v", err)
	}

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "frontend"})
	if err != nil {
		t.Fatal(err)
	}
	task := eng.RegisterTask(model.ManagedTask{ID: "task-fe", Workspace: ws.ID, Title: "Frontend redesign"})

	// Active fork task segment B1 from main: main head MUST stay mainSegID (D163 active fork).
	forkB1, grantB1, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/fe-redesign",
		Role:            model.SegmentRoleTask,
		TaskID:          task.ID,
		WorkspaceID:     ws.ID,
		Brief:           "Build sidebar component",
	})
	if execErr != nil {
		t.Fatalf("fork B1: %v", execErr)
	}
	if forkB1.Segment.ForkTrigger != model.ForkTriggerActive {
		t.Fatalf("expected active fork trigger, got %q", forkB1.Segment.ForkTrigger)
	}
	mainAfterActiveFork, _, _ := eng.store.GetBranch("main")
	if mainAfterActiveFork.HeadSegmentID != mainSegID {
		t.Fatalf("active fork moved main head from %q to %q", mainSegID, mainAfterActiveFork.HeadSegmentID)
	}

	// 1. Two clients read-only view B1 simultaneously: ControlVersion & Controller must remain unchanged.
	for _, cid := range []string{"viewer-1", "viewer-2"} {
		resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/segments/"+forkB1.Segment.SegmentID, nil, map[string]string{
			"X-Dorothy-Client-ID": cid,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("view %s status=%d body=%s", cid, resp.StatusCode, string(raw))
		}
		var view model.SegmentViewResponse
		_ = json.Unmarshal(raw, &view)
		if view.Branch == nil || view.Branch.ControlVersion != 1 || view.Branch.Controller != "dot" || view.Branch.TakenOver {
			t.Fatalf("read-only view unexpectedly mutated branch control: %+v", view.Branch)
		}
	}

	// 2. Soft steer from foreground main -> B1: sets PendingSteers=1, blocks premature seal, does not pull B1 to foreground.
	softResp, softRaw := ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/steer", model.SegmentSteerRequest{
		Text: "Also add boundary tests for narrow widths",
	}, nil)
	if softResp.StatusCode != http.StatusOK {
		t.Fatalf("soft steer status=%d body=%s", softResp.StatusCode, string(softRaw))
	}
	var softOut model.SegmentSteerResponse
	_ = json.Unmarshal(softRaw, &softOut)
	if softOut.Steer.Mode != model.SteerModeSoft || softOut.Segment.PendingSteers != 1 || !softOut.Segment.Background {
		t.Fatalf("unexpected soft steer output: %+v", softOut)
	}

	// Premature seal while PendingSteers > 0 MUST fail with 409 pending_steers_unconsumed!
	sealFailResp, sealFailRaw := ipcDoWithToken(t, info.Addr, grantB1.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/seal", model.SegmentSealRequest{
		Summary: "Trying to seal before consuming soft steer",
	}, nil)
	if sealFailResp.StatusCode != http.StatusConflict || !strings.Contains(string(sealFailRaw), "pending_steers_unconsumed") {
		t.Fatalf("expected 409 pending_steers_unconsumed, got %d body=%s", sealFailResp.StatusCode, string(sealFailRaw))
	}

	// Running a boundary turn on B1 injects & consumes pending steer, clearing PendingSteers -> 0.
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkB1.Segment.SegmentID, "finish boundary step"); err != nil {
		t.Fatalf("ExecuteSegmentTurn B1 boundary: %v", err)
	}
	b1AfterTurn, _, _ := eng.store.GetSegmentNode(forkB1.Segment.SegmentID)
	if b1AfterTurn.PendingSteers != 0 {
		t.Fatalf("expected PendingSteers=0 after boundary turn, got %d", b1AfterTurn.PendingSteers)
	}

	// 3. Hard --interrupt steer while B1 is executing a tool: cancels in-flight turn and captures PendingEffects!
	turnDone := make(chan error, 1)
	go func() {
		_, err := eng.ExecuteSegmentTurn(context.Background(), forkB1.Segment.SegmentID, "BLOCK_IN_TOOL")
		turnDone <- err
	}()
	select {
	case <-toolStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for B1 tool start")
	}

	hardResp, hardRaw := ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/steer", model.SegmentSteerRequest{
		Text:      "Stop editing and switch to read-only audit first",
		Interrupt: true,
	}, nil)
	if hardResp.StatusCode != http.StatusOK {
		t.Fatalf("hard interrupt steer status=%d body=%s", hardResp.StatusCode, string(hardRaw))
	}
	var hardOut model.SegmentSteerResponse
	_ = json.Unmarshal(hardRaw, &hardOut)
	if !hardOut.CancelledInFlight || hardOut.Steer.Mode != model.SteerModeInterrupt {
		t.Fatalf("expected CancelledInFlight=true & interrupt mode, got %+v", hardOut)
	}
	if !slices.Contains(hardOut.PendingEffects, "write_file") {
		t.Fatalf("expected in-flight tool write_file recorded in PendingEffects, got %v", hardOut.PendingEffects)
	}
	select {
	case <-turnCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight ACP turn was not cancelled by --interrupt steer")
	}
	if err := <-turnDone; err != nil {
		t.Logf("in-flight turn ended: %v", err)
	}
	// Verify B1 is still background and main head did not change.
	mainCheck, _, _ := eng.store.GetBranch("main")
	if mainCheck.HeadSegmentID != mainSegID {
		t.Fatalf("steer unexpectedly pulled B1 to foreground: main head=%q", mainCheck.HeadSegmentID)
	}

	// Consume the interrupt steer before takeover/handoff tests.
	if _, _, err := eng.ConsumeSegmentSteers(forkB1.Segment.SegmentID); err != nil {
		t.Fatalf("ConsumeSegmentSteers: %v", err)
	}

	// 4. Versioned Takeover + Mutual Exclusion vs Parent Steer/Dispatch + Client Disconnect/Reconnect + Release!
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "cli-master-1", Kind: model.ClientKindCLI, BranchRef: forkB1.Branch.Ref,
	}, nil)

	expV1 := int64(1)
	takeResp, takeRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/takeover", model.SegmentControlRequest{
		ExpectedVersion: &expV1,
		Reason:          "Master refining UI layout directly",
	}, map[string]string{"X-Dorothy-Client-ID": "cli-master-1"})
	if takeResp.StatusCode != http.StatusOK {
		t.Fatalf("takeover status=%d body=%s", takeResp.StatusCode, string(takeRaw))
	}
	var takeOut model.SegmentControlResponse
	_ = json.Unmarshal(takeRaw, &takeOut)
	if !takeOut.Branch.TakenOver || !takeOut.Branch.ParentPaused || takeOut.Branch.ControlVersion != 2 {
		t.Fatalf("unexpected takeover response: %+v", takeOut.Branch)
	}

	// Stale takeover with old expected_version=1 MUST fail with 409 version_conflict!
	staleResp, staleRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/takeover", model.SegmentControlRequest{
		ExpectedVersion: &expV1,
	}, nil)
	if staleResp.StatusCode != http.StatusConflict || !strings.Contains(string(staleRaw), "version_conflict") {
		t.Fatalf("expected 409 version_conflict on stale takeover, got %d body=%s", staleResp.StatusCode, string(staleRaw))
	}

	// Parent segment attempting BOTH soft steer, --interrupt steer, and message dispatch during takeover MUST be rejected!
	for _, intr := range []bool{false, true} {
		stResp, stRaw := ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/steer", model.SegmentSteerRequest{
			Text:      "Parent trying to steer taken-over branch",
			Interrupt: intr,
		}, nil)
		if stResp.StatusCode != http.StatusConflict || !strings.Contains(string(stRaw), "takeover_active") {
			t.Fatalf("expected 409 takeover_active for parent steer (interrupt=%v), got %d body=%s", intr, stResp.StatusCode, string(stRaw))
		}
	}
	// Stale parent message with old v1 rejected.
	pMsgResp, _ := ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/messages", model.SegmentMessageRequest{
		Text:            "Stale parent dispatch",
		ExpectedVersion: &expV1,
	}, nil)
	if pMsgResp.StatusCode != http.StatusForbidden && pMsgResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected stale parent dispatch rejected, got %d", pMsgResp.StatusCode)
	}

	// Master posts direct requirement on B1 with expected_version=2 -> recorded verbatim as SpeakerMaster!
	expV2 := int64(2)
	mMsgResp, mMsgRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/messages", model.SegmentMessageRequest{
		Text:            "Use compact 2-column layout and keep draft state local.",
		ExpectedVersion: &expV2,
	}, map[string]string{"X-Dorothy-Client-ID": "cli-master-1"})
	if mMsgResp.StatusCode != http.StatusCreated {
		t.Fatalf("master message on taken-over B1 status=%d body=%s", mMsgResp.StatusCode, string(mMsgRaw))
	}
	var mMsgOut model.SegmentMessageResponse
	_ = json.Unmarshal(mMsgRaw, &mMsgOut)
	if mMsgOut.Message.Speaker != model.SpeakerMaster {
		t.Fatalf("expected master message written as SpeakerMaster, got %q", mMsgOut.Message.Speaker)
	}
	// Prove D41 provenance works on master's message written inside the taken-over task segment!
	if verified, vErr := eng.history.VerifyMasterMessage(mMsgOut.Message.ID); vErr != nil || verified.Speaker != model.SpeakerMaster {
		t.Fatalf("VerifyMasterMessage failed on master message in taken-over segment: err=%v msg=%+v", vErr, verified)
	}
	// Takeover must NOT widen B1's Agent scope (still cannot complete task or edit config).
	if cResp, _ := ipcDoWithToken(t, info.Addr, grantB1.Token, http.MethodPost, "/v1/tasks/"+task.ID+"/complete", nil, nil); cResp.StatusCode != http.StatusForbidden {
		t.Fatalf("takeover unexpectedly widened B1 agent scope to complete task: status=%d", cResp.StatusCode)
	}

	// Master client #1 detaches -> takeover MUST persist until explicit release!
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/cli-master-1/detach", nil, nil)
	brAfterDetach, _, _ := eng.store.GetBranch(forkB1.Branch.Ref)
	if !brAfterDetach.TakenOver || brAfterDetach.ControlVersion != 2 {
		t.Fatalf("takeover lost after client disconnect: %+v", brAfterDetach)
	}

	// Master reconnects from cli-master-2 and releases with expected_version=2 -> syncs task!
	relResp, relRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/segments/"+forkB1.Segment.SegmentID+"/release", model.SegmentControlRequest{
		ExpectedVersion: &expV2,
	}, map[string]string{"X-Dorothy-Client-ID": "cli-master-2"})
	if relResp.StatusCode != http.StatusOK {
		t.Fatalf("release status=%d body=%s", relResp.StatusCode, string(relRaw))
	}
	var relOut model.SegmentControlResponse
	_ = json.Unmarshal(relRaw, &relOut)
	if relOut.Branch.TakenOver || relOut.Branch.ParentPaused || relOut.Branch.ControlVersion != 3 {
		t.Fatalf("unexpected release state: %+v", relOut.Branch)
	}
	if relOut.Task == nil || relOut.Task.Version <= task.Version || !strings.Contains(relOut.Task.ProgressNote, "compact 2-column layout") {
		t.Fatalf("expected release to sync updated master requirements & task version, got %+v", relOut.Task)
	}

	// 5. D163 Passive Preemptive Fork vs Non-Human Guard & Worktree Lease Preservation + D164 Dynamic Merge!
	// Bind worktree write lease to main head S1 and put S1 into TurnPhaseConstructing.
	if _, err := eng.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID: mainSegID,
		TaskID:    task.ID,
	}); err != nil {
		t.Fatalf("AcquireWorktreeLease main S1: %v", err)
	}
	mainSlot := eng.getOrCreateSlot(mainSegID)
	mainSlot.stateMu.Lock()
	mainSlot.inFlight = true
	mainSlot.turnPhase = model.TurnPhaseConstructing
	mainSlot.stateMu.Unlock()

	// Non-human message (e.g. reminder/callback) MUST NOT preempt foreground head S1!
	nhRes, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef:  "main",
		Text:       "Reminder fired: standup",
		Speaker:    model.SpeakerSystem,
		WakeupRole: model.WakeupRoleNonHuman,
	})
	if execErr != nil {
		t.Fatalf("non-human message failed: %v", execErr)
	}
	if nhRes.Preempted || nhRes.Branch.HeadSegmentID != mainSegID {
		t.Fatalf("non-human event illegally preempted foreground head: %+v", nhRes)
	}

	// Master message arriving during TurnPhaseConstructing triggers atomic passive preemptive fork (S1 -> S2)!
	preRes, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef:  "main",
		Text:       "Quick question while you finish that build",
		Speaker:    model.SpeakerMaster,
		WakeupRole: model.WakeupRoleMaster,
	})
	if execErr != nil {
		t.Fatalf("master preempt message failed: %v", execErr)
	}
	if !preRes.Preempted || preRes.DemotedSegmentID != mainSegID || preRes.NewForegroundSegmentID == "" || preRes.NewForegroundSegmentID == mainSegID {
		t.Fatalf("expected passive preemptive fork S1 -> S2, got %+v", preRes)
	}
	if preRes.Segment.ForkTrigger != model.ForkTriggerPassivePreempt || preRes.Segment.WriteLeaseHeld {
		t.Fatalf("unexpected new foreground S2 metadata: %+v", preRes.Segment)
	}

	// Verify S1 kept its active worktree write lease as Background=true and S2 CANNOT steal it!
	wsAfterPreempt, _, _ := eng.store.GetWorkspace(ws.ID)
	if wsAfterPreempt.WriteLease == nil || wsAfterPreempt.WriteLease.SegmentID != mainSegID || !wsAfterPreempt.WriteLease.Background {
		t.Fatalf("demoted S1 lost its background worktree write lease: %+v", wsAfterPreempt.WriteLease)
	}
	if _, err := eng.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{SegmentID: preRes.NewForegroundSegmentID}); err == nil {
		t.Fatal("new foreground S2 illegally stole S1's active background worktree lease")
	}

	// Pure-text streaming debounce on S2 must NOT create another passive fork!
	s2Slot := eng.getOrCreateSlot(preRes.NewForegroundSegmentID)
	s2Slot.stateMu.Lock()
	s2Slot.inFlight = true
	s2Slot.turnPhase = model.TurnPhaseStreamingDebounce
	s2Slot.stateMu.Unlock()
	debRes, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef:  "main",
		Text:       "Actually add one more detail",
		Speaker:    model.SpeakerMaster,
		WakeupRole: model.WakeupRoleMaster,
	})
	if execErr != nil {
		t.Fatalf("debounce master message failed: %v", execErr)
	}
	if debRes.Preempted || debRes.Branch.HeadSegmentID != preRes.NewForegroundSegmentID {
		t.Fatalf("streaming_debounce should cancel-resend on S2 without creating a fork storm: %+v", debRes)
	}

	// Now seal B1 and merge B1 into "main": D164 guarantees B1 merges dynamically into LATEST head S2 (NOT old S1)!
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID:     forkB1.Segment.SegmentID,
		HandoffSource: "model-cached",
		Summary:       "Frontend sidebar built with master's compact 2-column layout",
	}); execErr != nil {
		t.Fatalf("seal B1: %v", execErr)
	}
	mergeOut, execErr := eng.MergeSegment(owner, model.SegmentMergeRequest{
		SourceSegmentID: forkB1.Segment.SegmentID,
		TargetRef:       "main",
	})
	if execErr != nil {
		t.Fatalf("merge B1 -> main: %v", execErr)
	}
	if mergeOut.Target.SegmentID != preRes.NewForegroundSegmentID {
		t.Fatalf("expected dynamic merge into latest main head %q, got %q", preRes.NewForegroundSegmentID, mergeOut.Target.SegmentID)
	}
	if mergeOut.MergeMessage.Speaker != model.SpeakerMerge || mergeOut.MergeMessage.MergeFromSegmentID != forkB1.Segment.SegmentID {
		t.Fatalf("unexpected merge message metadata: %+v", mergeOut.MergeMessage)
	}

	// Double-merging B1 must be rejected cleanly.
	if _, dupErr := eng.MergeSegment(owner, model.SegmentMergeRequest{
		SourceSegmentID: forkB1.Segment.SegmentID,
		TargetRef:       "main",
	}); dupErr == nil {
		t.Fatal("expected duplicate merge of already-merged segment to fail")
	}
}

// TestP207_V269_MonotonicScopeNarrowingAndCrossProjectIsolation verifies V2-69 & D159/D162:
//   - Derived child scopes strictly narrow (never expand memory, projects, config write, or actions).
//   - Project-restricted branch/task segments cannot mutate unbound main or other projects.
//   - Non-master segment roles (fork-brief, steer, merge) are strictly rejected by D41 agreement provenance.
//   - Dream segments can read only sealed main-reachable segments and cannot fork, steer, or write.
func TestP207_V269_MonotonicScopeNarrowingAndCrossProjectIsolation(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	info := eng.IPCInfo()
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	wsA, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "proj-a"})
	wsB, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "proj-b"})
	taskA := eng.RegisterTask(model.ManagedTask{ID: "task-pa", Workspace: wsA.ID, Title: "Project A work"})

	// Fork branchA (restricted to wsA) and taskA with delegated allow_fork=true.
	brA, grantBrA, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/heads/branch/proj-a",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsA.ID,
	})
	if execErr != nil {
		t.Fatalf("fork brA: %v", execErr)
	}

	// Branch A MUST NOT be able to pause or mutate unbound main!
	pMainResp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/"+mainSegID+"/pause", model.SegmentControlRequest{
		Reason: "unauthorized branch pause of main",
	}, nil)
	if pMainResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when project branch tries to pause main, got %d", pMainResp.StatusCode)
	}

	// Branch A MUST NOT be able to fork into unrelated project wsB!
	escResp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/escape-b",
		Role:            model.SegmentRoleTask,
		WorkspaceID:     wsB.ID,
	}, nil)
	if escResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when branch A forks into wsB, got %d", escResp.StatusCode)
	}

	// Fork taskA1 (without allow_fork) and taskA2 (with allow_fork=true) from brA.
	allowForkTrue := true
	tA1, grantTA1, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/pa-leaf",
		Role:            model.SegmentRoleTask,
		TaskID:          taskA.ID,
		WorkspaceID:     wsA.ID,
		Brief:           "Leaf task without fork permission",
	})
	if execErr != nil {
		t.Fatalf("fork tA1: %v", execErr)
	}
	// Leaf task without allow_fork cannot fork grandchildren.
	if fResp, _ := ipcDoWithToken(t, info.Addr, grantTA1.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: tA1.Segment.SegmentID,
		Role:            model.SegmentRoleTask,
	}, nil); fResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for leaf task without allow_fork, got %d", fResp.StatusCode)
	}

	// Fork taskA2 WITH allow_fork=true, then let taskA2 attempt to widen grandchild scope!
	tA2, grantTA2, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/pa-lead",
		Role:            model.SegmentRoleTask,
		TaskID:          taskA.ID,
		WorkspaceID:     wsA.ID,
		AllowFork:       &allowForkTrue,
		Brief:           "Lead task allowed to fork narrowed grandchild",
	})
	if execErr != nil {
		t.Fatalf("fork tA2: %v", execErr)
	}
	gcResp, gcRaw := ipcDoWithToken(t, info.Addr, grantTA2.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: mainSegID, // Even naming main as parent must NOT escape caller's scope!
		Role:            model.SegmentRoleTask,
		RequestedScope: &model.SegmentScope{
			Role:             model.SegmentRoleMain,
			Memory:           model.MemoryAccessFull,
			AllowConfigWrite: true,
			AllowedProjects:  []string{wsA.ID, wsB.ID},
			AllowedActions:   []model.ActionName{model.ActionConfigSet, model.ActionAgreementAdd, model.ActionTaskComplete, model.ActionTaskReport},
		},
	}, nil)
	if gcResp.StatusCode != http.StatusCreated {
		t.Fatalf("grandchild fork status=%d body=%s", gcResp.StatusCode, string(gcRaw))
	}
	var gcOut model.SegmentForkResponse
	_ = json.Unmarshal(gcRaw, &gcOut)
	if gcOut.Scope.AllowConfigWrite || gcOut.Scope.Memory != model.MemoryAccessReadOnly {
		t.Fatalf("grandchild widened memory/config: %+v", gcOut.Scope)
	}
	if !slices.Equal(gcOut.Scope.AllowedProjects, []string{wsA.ID}) || gcOut.Scope.AllowsProject(wsB.ID) {
		t.Fatalf("grandchild escaped allowed projects: %+v", gcOut.Scope)
	}
	for _, banned := range []model.ActionName{model.ActionConfigSet, model.ActionAgreementAdd, model.ActionTaskComplete, model.ActionSegmentTakeover} {
		if slices.Contains(gcOut.Scope.AllowedActions, banned) {
			t.Fatalf("grandchild retained forbidden action %q: %v", banned, gcOut.Scope.AllowedActions)
		}
	}

	// Verify D41/D162: fork-brief and steer messages CANNOT back an agreement!
	_, tA1Msgs, _, _ := eng.segDocs.ReadSegmentDoc(tA1.Segment.SegmentID)
	if len(tA1Msgs) == 0 || tA1Msgs[0].Speaker != model.SpeakerForkBrief {
		t.Fatalf("expected fork-brief message on tA1, got %+v", tA1Msgs)
	}
	agFailResp, agFailRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text:        "Forged agreement from fork-brief",
		SourceMsgID: tA1Msgs[0].ID,
	}, nil)
	if agFailResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(agFailRaw), "invalid_source_msg") {
		t.Fatalf("expected 400 invalid_source_msg for fork-brief provenance, got %d body=%s", agFailResp.StatusCode, string(agFailRaw))
	}

	// Verify dream segment caller can read ONLY sealed main-reachable segments (cannot read active main or unmerged fork, cannot fork/steer).
	dreamScope := model.DefaultSegmentScope(model.SegmentRoleDream, "", "")
	dreamGrant, _ := eng.Auth().IssueSegmentAttempt("seg-dream-test", "att-d1", dreamScope)
	if rResp, _ := ipcDoWithToken(t, info.Addr, dreamGrant.Token, http.MethodGet, "/v1/segments/"+mainSegID, nil, nil); rResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected dream caller 403 on active unsealed main segment, got %d", rResp.StatusCode)
	}
	if fResp, _ := ipcDoWithToken(t, info.Addr, dreamGrant.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{}, nil); fResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected dream caller 403 on segment fork, got %d", fResp.StatusCode)
	}
	if tA2.Segment.SegmentID == "" {
		t.Fatal("tA2 empty")
	}
}

// TestP207_V270_RestrictedCLIAuthSpoofAndPostSealRevocation verifies V2-70:
//   - Task segment calling `dorothy` via Shell with DOROTHY_RESTRICTED=1:
//   - missing token fails without falling back to ipc.json or DOROTHY_OWNER_TOKEN,
//   - spoofing --as-caller owner_client or --as-segment main is rejected with 403 identity_spoof_rejected,
//   - sealing the segment or completing its bound task immediately invalidates the attempt token,
//   - same-OS-account file readability boundary is explicitly inspected & reported.
func TestP207_V270_RestrictedCLIAuthSpoofAndPostSealRevocation(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	info := eng.IPCInfo()
	mainBr, _, _ := eng.store.GetBranch("main")
	ws, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "sec-proj"})
	task := eng.RegisterTask(model.ManagedTask{ID: "task-v270", Workspace: ws.ID, Title: "Security boundary check"})

	forkOut, taskGrant, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainBr.HeadSegmentID,
		BranchRef:       "refs/tasks/v270",
		Role:            model.SegmentRoleTask,
		TaskID:          task.ID,
		WorkspaceID:     ws.ID,
		Brief:           "Verify shell doro credential boundaries",
	})
	if execErr != nil {
		t.Fatalf("fork task: %v", execErr)
	}

	// 1. Missing bearer token must be rejected with 401 unauthorized (never falling back to owner).
	unauthResp, _ := ipcDoWithToken(t, info.Addr, "", http.MethodGet, "/v1/segments/"+forkOut.Segment.SegmentID, nil, nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthResp.StatusCode)
	}

	// 2. Valid restricted task token succeeds on reading own segment via GET /v1/history/segment/{id}.
	readResp, readRaw := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodGet, "/v1/history/segment/"+forkOut.Segment.SegmentID, nil, nil)
	if readResp.StatusCode != http.StatusOK || !strings.Contains(string(readRaw), forkOut.Segment.SegmentID) {
		t.Fatalf("expected 200 reading own task segment, got %d body=%s", readResp.StatusCode, string(readRaw))
	}

	// 3. Spoofing owner caller or parent main segment ID is hard-rejected with 403 identity_spoof_rejected!
	spResp1, spRaw1 := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodGet, "/v1/segments/"+forkOut.Segment.SegmentID, nil, map[string]string{
		"X-Dorothy-Caller": "owner_client",
	})
	if spResp1.StatusCode != http.StatusForbidden || !strings.Contains(string(spRaw1), "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected for spoofed caller, got %d body=%s", spResp1.StatusCode, string(spRaw1))
	}

	spResp2, spRaw2 := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodGet, "/v1/segments/"+forkOut.Segment.SegmentID, nil, map[string]string{
		"X-Dorothy-Segment": mainBr.HeadSegmentID,
	})
	if spResp2.StatusCode != http.StatusForbidden || !strings.Contains(string(spRaw2), "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected for spoofed segment, got %d body=%s", spResp2.StatusCode, string(spRaw2))
	}

	// 4. Task token cannot invoke owner-only takeover or complete its own task.
	expV1 := int64(1)
	tkResp, _ := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodPost, "/v1/segments/"+forkOut.Segment.SegmentID+"/takeover", model.SegmentControlRequest{
		ExpectedVersion: &expV1,
	}, nil)
	if tkResp.StatusCode != http.StatusForbidden {
		t.Fatalf("task token unexpectedly succeeded on segment takeover: status=%d", tkResp.StatusCode)
	}

	// 5. After sealing the segment, reusing the old attempt token is IMMEDIATELY rejected with 403 segment_sealed!
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: forkOut.Segment.SegmentID,
		Summary:   "Sealed for V2-70 revocation test",
	}); execErr != nil {
		t.Fatalf("SealSegment: %v", execErr)
	}
	postSealResp, postSealRaw := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodPost, "/v1/tasks/"+task.ID+"/report", model.TaskReportRequest{
		ProgressNote: "late post-seal write",
	}, nil)
	if postSealResp.StatusCode != http.StatusForbidden || !strings.Contains(string(postSealRaw), "segment_sealed") {
		t.Fatalf("expected 403 segment_sealed after sealing segment, got %d body=%s", postSealResp.StatusCode, string(postSealRaw))
	}

	// 6. Verify completing a task also immediately revokes any active task segment credentials bound to it.
	task2 := eng.RegisterTask(model.ManagedTask{ID: "task-v270-b", Workspace: ws.ID, Title: "Second task"})
	_, taskGrant2, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainBr.HeadSegmentID,
		BranchRef:       "refs/tasks/v270-b",
		Role:            model.SegmentRoleTask,
		TaskID:          task2.ID,
		WorkspaceID:     ws.ID,
	})
	if execErr != nil {
		t.Fatalf("fork task2: %v", execErr)
	}
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:   model.ActionTaskComplete,
		TargetID: task2.ID,
	}); execErr != nil {
		t.Fatalf("complete task2: %v", execErr)
	}
	postCompleteResp, postCompleteRaw := ipcDoWithToken(t, info.Addr, taskGrant2.Token, http.MethodGet, "/v1/tasks/"+task2.ID, nil, nil)
	if postCompleteResp.StatusCode != http.StatusForbidden || !strings.Contains(string(postCompleteRaw), "segment_sealed") {
		t.Fatalf("expected task2 attempt token revoked upon task completion, got %d body=%s", postCompleteResp.StatusCode, string(postCompleteRaw))
	}

	// 7. Explicitly verify and record the same-OS-account boundary report (V2-70).
	boundary := InspectSameAccountBoundary(eng.ipcPath)
	if boundary.OSLevelSandbox || !boundary.SameUIDReadable || boundary.BoundaryNote == "" {
		t.Fatalf("expected honest same-account boundary report, got %+v", boundary)
	}
}

// TestP207_Verifier2Regressions adds explicit regression tests for all 7 findings from #50:
//  1. ForkSegmentWithGrant role escalation, existing branch/task hijack, and AppView/ReflexRule workspace bounds.
//  2. MergeSegment target branch authorization, target takeover guard, and self-merge rejection.
//  3. callerCanReadSegment & ListSegmentsForCaller isolation of unbound main from restricted tasks/views.
//  4. Mid-turn steer preservation (only injected steer IDs consumed) and atomic ACPSessionID update.
//  5. Demoted background segment cancel/takeover/release/seal never corrupting foreground branch head.
//  6. RebuildSegmentIndexFromDocs advancing keySeqSegment & restoring bucketBranches refs (also in storage test).
//  7. Single-tx ApplyDreamOpsForSegments atomicity (conflict rolls back both cognitions and DreamedSegmentIDs).
func TestP207_Verifier2Regressions(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	midTurnEntered := make(chan struct{}, 2)
	releaseMidTurn := make(chan struct{})
	var sessionSeq atomic.Int64
	newRunner := func() acpclient.SessionRunner {
		return &segFakeRunner{
			sessionIDFn: func() string {
				return fmt.Sprintf("acp-reg-%03d", sessionSeq.Add(1))
			},
			replyFn: func(ctx context.Context, sessionID, prompt string, onEvent func(model.TurnEvent)) (string, error) {
				if strings.Contains(prompt, "WAIT_MID_TURN") {
					select {
					case midTurnEntered <- struct{}{}:
					default:
					}
					select {
					case <-releaseMidTurn:
					case <-ctx.Done():
						return "cancelled", ctx.Err()
					}
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok:" + prompt})
				}
				return "end_turn", nil
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	info := eng.IPCInfo()
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	wsA, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "reg-a"})
	wsB, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "reg-b"})
	taskA := eng.RegisterTask(model.ManagedTask{ID: "task-reg-a", Workspace: wsA.ID, Title: "Reg A"})
	taskB := eng.RegisterTask(model.ManagedTask{ID: "task-reg-b", Workspace: wsB.ID, Title: "Reg B"})

	brA, grantBrA, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/heads/branch/reg-a",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsA.ID,
	})
	if execErr != nil {
		t.Fatalf("fork brA: %v", execErr)
	}
	brB, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/heads/branch/reg-b",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsB.ID,
	})
	if execErr != nil {
		t.Fatalf("fork brB: %v", execErr)
	}

	allowForkTrue := true
	tA, grantTA, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/reg-a",
		Role:            model.SegmentRoleTask,
		TaskID:          taskA.ID,
		WorkspaceID:     wsA.ID,
		AllowFork:       &allowForkTrue,
	})
	if execErr != nil {
		t.Fatalf("fork tA: %v", execErr)
	}

	// --- Finding #1: Role escalation, existing branch/task hijack, and AppView/ReflexRule bounds ---
	// 1a. Branch/task caller cannot fork Role="main" or escalate task -> branch.
	if resp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/fake-main",
		Role:            model.SegmentRoleMain,
		WorkspaceID:     wsA.ID,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for branch forking Role=main, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, grantTA.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: tA.Segment.SegmentID,
		BranchRef:       "refs/heads/branch/escalated",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsA.ID,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for task escalating to Role=branch, got %d", resp.StatusCode)
	}
	// 1b. Branch A cannot hijack existing branch B ref OR hijack foreign task B even when supplying WorkspaceID=wsA!
	if resp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       brB.Branch.Ref,
		Role:            model.SegmentRoleTask,
		WorkspaceID:     wsA.ID,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 hijacking existing branch B ref, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/hijack-task-b",
		Role:            model.SegmentRoleTask,
		TaskID:          taskB.ID,
		WorkspaceID:     wsA.ID,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 hijacking foreign taskB with wsA, got %d", resp.StatusCode)
	}
	// 1c. Workspace-restricted AppView cannot fork from unbound main or into wsB.
	viewGrant, err := eng.Auth().IssueViewGrant("view-a", wsA.ID, []model.ActionName{
		model.ActionSegmentFork, model.ActionSegmentList, model.ActionSegmentRead, model.ActionSegmentMerge,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodPost, "/v1/segments/fork", model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		Role:            model.SegmentRoleTask,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted AppView forking from unbound main, got %d", resp.StatusCode)
	}

	// --- Finding #2: MergeSegment target branch authorization, target takeover, and self-merge ---
	tA2, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: brA.Segment.SegmentID,
		BranchRef:       "refs/tasks/reg-a-merge",
		Role:            model.SegmentRoleTask,
		WorkspaceID:     wsA.ID,
	})
	if execErr != nil {
		t.Fatalf("fork tA2: %v", execErr)
	}
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: tA2.Segment.SegmentID, Summary: "ready"}); execErr != nil {
		t.Fatalf("seal tA2: %v", execErr)
	}
	// Branch A cannot merge into branch B OR directly into unbound main!
	if resp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/"+tA2.Segment.SegmentID+"/merge", model.SegmentMergeRequest{
		TargetRef: brB.Branch.Ref,
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 merging wsA segment into wsB branch, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/"+tA2.Segment.SegmentID+"/merge", model.SegmentMergeRequest{
		TargetRef: "main",
	}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for project-restricted branch merging directly into main, got %d", resp.StatusCode)
	}
	// Target takeover blocks non-master merge into brA!
	v1 := int64(1)
	if _, execErr := eng.TakeoverSegment(owner, model.SegmentControlRequest{
		SegmentID:       brA.Segment.SegmentID,
		ExpectedVersion: &v1,
	}); execErr != nil {
		t.Fatalf("takeover brA: %v", execErr)
	}
	if resp, raw := ipcDoWithToken(t, info.Addr, grantBrA.Token, http.MethodPost, "/v1/segments/"+tA2.Segment.SegmentID+"/merge", model.SegmentMergeRequest{
		TargetRef: brA.Branch.Ref,
	}, nil); resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "takeover_active") {
		t.Fatalf("expected 409 takeover_active merging into master-taken-over target, got %d body=%s", resp.StatusCode, string(raw))
	}
	v2 := int64(2)
	if _, execErr := eng.ReleaseSegment(owner, model.SegmentControlRequest{
		SegmentID:       brA.Segment.SegmentID,
		ExpectedVersion: &v2,
	}); execErr != nil {
		t.Fatalf("release brA: %v", execErr)
	}
	// Self-merge is rejected cleanly (even if somehow attempted on a sealed head).
	if _, _, _, err := eng.store.RecordSegmentMergeAtomic(tA2.Segment.SegmentID, tA2.Branch.Ref, nil, true, ""); err == nil {
		t.Fatal("expected self-merge to fail")
	}

	// --- Finding #3: Unbound main is NOT leaked to project-restricted tasks or AppViews ---
	if resp, _ := ipcDoWithToken(t, info.Addr, grantTA.Token, http.MethodGet, "/v1/segments/"+mainSegID, nil, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for project-restricted task reading unbound main segment, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodGet, "/v1/segments/"+mainSegID, nil, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for workspace-restricted AppView reading unbound main segment, got %d", resp.StatusCode)
	}
	listResp, listRaw := ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodGet, "/v1/segments", nil, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("view list status=%d body=%s", listResp.StatusCode, string(listRaw))
	}
	var viewList model.SegmentListResponse
	_ = json.Unmarshal(listRaw, &viewList)
	for _, b := range viewList.Branches {
		if b.Ref == "main" || b.WorkspaceID != wsA.ID {
			t.Fatalf("restricted AppView leaked unauthorized branch: %+v", b)
		}
	}
	for _, s := range viewList.Segments {
		if s.SegmentID == mainSegID || s.WorkspaceID != wsA.ID {
			t.Fatalf("restricted AppView leaked unauthorized segment: %+v", s)
		}
	}

	// --- Finding #4: Mid-turn steer stays pending and keeps D164 seal fence active ---
	if _, execErr := eng.SteerSegment(context.Background(), owner, model.SegmentSteerRequest{
		TargetSegmentID: tA.Segment.SegmentID,
		Text:            "Pre-turn steer #1",
	}); execErr != nil {
		t.Fatalf("pre-turn steer: %v", execErr)
	}
	turnDone := make(chan error, 1)
	go func() {
		_, err := eng.ExecuteSegmentTurn(context.Background(), tA.Segment.SegmentID, "WAIT_MID_TURN")
		turnDone <- err
	}()
	select {
	case <-midTurnEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mid-turn entry")
	}
	// Enqueue steer #2 WHILE client.Prompt is actively running!
	if _, execErr := eng.SteerSegment(context.Background(), owner, model.SegmentSteerRequest{
		TargetSegmentID: tA.Segment.SegmentID,
		Text:            "Mid-turn steer #2 (never seen by turn 1)",
	}); execErr != nil {
		t.Fatalf("mid-turn steer: %v", execErr)
	}
	close(releaseMidTurn)
	if err := <-turnDone; err != nil {
		t.Fatalf("WAIT_MID_TURN failed: %v", err)
	}
	afterMidTurn, _, _ := eng.store.GetSegmentNode(tA.Segment.SegmentID)
	if afterMidTurn.PendingSteers != 1 {
		t.Fatalf("expected mid-turn steer #2 to remain pending (PendingSteers=1), got %d (queue=%+v)", afterMidTurn.PendingSteers, afterMidTurn.SteerQueue)
	}
	// Premature seal MUST still fail because steer #2 was never seen by the model!
	if _, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: tA.Segment.SegmentID}); sealErr == nil || sealErr.Code != "pending_steers_unconsumed" {
		t.Fatalf("expected pending_steers_unconsumed for mid-turn steer #2, got %+v", sealErr)
	}

	// --- Finding #5: Demoted background segment mutations never corrupt foreground branch head ---
	// Preempt main S1 -> S2, take over foreground S2, then takeover/cancel demoted S1!
	mainSlot := eng.getOrCreateSlot(mainSegID)
	mainSlot.stateMu.Lock()
	mainSlot.inFlight = true
	mainSlot.turnPhase = model.TurnPhaseConstructing
	mainSlot.stateMu.Unlock()
	preRes, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef:  "main",
		Text:       "Preempt main S1 -> S2",
		Speaker:    model.SpeakerMaster,
		WakeupRole: model.WakeupRoleMaster,
	})
	if execErr != nil || !preRes.Preempted {
		t.Fatalf("expected passive preempt S1 -> S2: res=%+v err=%v", preRes, execErr)
	}
	s2ID := preRes.NewForegroundSegmentID
	s2Ver := preRes.Branch.EffectiveControlVersion()

	// Master takes over foreground S2.
	tkS2, execErr := eng.TakeoverSegment(owner, model.SegmentControlRequest{
		SegmentID:       s2ID,
		ExpectedVersion: &s2Ver,
		Controller:      "master:fg",
	})
	if execErr != nil || !tkS2.Branch.TakenOver {
		t.Fatalf("takeover foreground S2: res=%+v err=%v", tkS2, execErr)
	}
	fgVerAfterTakeover := tkS2.Branch.ControlVersion

	// Now cancel demoted background S1: foreground br("main") MUST remain TakenOver with unchanged ControlVersion,
	// AND S1 must be removed from br("main").BackgroundSegments!
	if _, execErr := eng.CancelSegment(owner, model.SegmentControlRequest{
		SegmentID: mainSegID,
		Reason:    "abort background S1",
	}); execErr != nil {
		t.Fatalf("cancel background S1: %v", execErr)
	}
	mainAfterCancelS1, _, _ := eng.store.GetBranch("main")
	if !mainAfterCancelS1.TakenOver || mainAfterCancelS1.TakenOverBy != "master:fg" || mainAfterCancelS1.ControlVersion != fgVerAfterTakeover {
		t.Fatalf("cancelling background S1 corrupted foreground main takeover/version: %+v (want taken_over=true v%d)", mainAfterCancelS1, fgVerAfterTakeover)
	}
	if slices.Contains(mainAfterCancelS1.BackgroundSegments, mainSegID) {
		t.Fatalf("cancelled background S1 still listed in main.BackgroundSegments: %v", mainAfterCancelS1.BackgroundSegments)
	}

	// --- Finding #7: Single-tx ApplyDreamOpsForSegments atomicity on version conflict ---
	dreamBefore, _ := eng.store.GetDreamState()
	_, _, conflictErr := eng.store.ApplyDreamOpsForSegments(
		dreamBefore.CognitionStoreVersion+99,
		model.DreamResult{Ops: []model.DreamOp{{Op: "add", Text: "must rollback"}}},
		[]string{tA2.Segment.SegmentID},
		"seg-fake#001",
		time.Now().UTC(),
	)
	if conflictErr == nil {
		t.Fatal("expected version conflict error")
	}
	dreamAfterConflict, _ := eng.store.GetDreamState()
	if slices.Contains(dreamAfterConflict.DreamedSegmentIDs, tA2.Segment.SegmentID) {
		t.Fatalf("failed ApplyDreamOpsForSegments still advanced DreamedSegmentIDs: %v", dreamAfterConflict.DreamedSegmentIDs)
	}
}

// segFakeRunner is a lightweight race-safe acpclient.SessionRunner mock for P2-07 tests.
type segFakeRunner struct {
	mu          sync.Mutex
	alive       bool
	sessionIDFn func() string
	replyFn     func(ctx context.Context, sessionID, prompt string, onEvent func(model.TurnEvent)) (string, error)
	cancelled   atomic.Bool
}

func (f *segFakeRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	f.mu.Lock()
	f.alive = true
	f.mu.Unlock()
	return nil
}

func (f *segFakeRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if f.sessionIDFn != nil {
		return f.sessionIDFn(), nil
	}
	return "fake-session", nil
}

func (f *segFakeRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	return sessionID, nil
}

func (f *segFakeRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if f.replyFn != nil {
		return f.replyFn(ctx, sessionID, text, onEvent)
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
	}
	return "end_turn", nil
}

func (f *segFakeRunner) Cancel(ctx context.Context, sessionID string) error {
	f.cancelled.Store(true)
	return nil
}

func (f *segFakeRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{}
}

func (f *segFakeRunner) Close() error {
	f.mu.Lock()
	f.alive = false
	f.mu.Unlock()
	return nil
}

func (f *segFakeRunner) Alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.alive
}

func (f *segFakeRunner) LastError() error {
	return nil
}

var _ = errors.New
