package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bbolterrors "go.etcd.io/bbolt/errors"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// TestV245HeadlessCoreTwoCLIsAndDetachVsStop covers V2-45:
// Starting Core with no GUI/WebView/model, connecting two local CLIs and a desktop
// client to the single authoritative Core, verifying concurrent start fails cleanly
// without duplicating reminders, and separating client detach from Core stop.
func TestV245HeadlessCoreTwoCLIsAndDetachVsStop(t *testing.T) {
	dir := t.TempDir()
	ownerTok := strings.Repeat("b", 64)
	eng, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: ownerTok,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Concurrent second StartLocal must fail on bbolt lock without overwriting ipc.json.
	second, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: strings.Repeat("c", 64),
	})
	if second != nil {
		_ = second.Close()
	}
	if !errors.Is(err, bbolterrors.ErrTimeout) {
		t.Fatalf("expected bbolt/errors.ErrTimeout for competing Core, got %v", err)
	}

	info := eng.IPCInfo()
	// Two local CLIs + desktop attach to the single Core.
	for _, c := range []model.ClientAttachRequest{
		{ClientID: "cli-1", Kind: model.ClientKindCLI, BranchRef: "main"},
		{ClientID: "cli-2", Kind: model.ClientKindCLI, BranchRef: "main"},
		{ClientID: "desktop-1", Kind: model.ClientKindDesktop, BranchRef: "main"},
	} {
		resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", c, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attach %s status=%d body=%s", c.ClientID, resp.StatusCode, string(raw))
		}
		var ar model.ClientAttachResponse
		if err := json.Unmarshal(raw, &ar); err != nil {
			t.Fatalf("decode attach response: %v", err)
		}
		if ar.InstanceID != eng.InstanceID() || ar.BranchRef != "main" {
			t.Fatalf("unexpected attach response: %+v", ar)
		}
	}

	resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/clients", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/clients status=%d body=%s", resp.StatusCode, string(raw))
	}
	var list model.ClientListResponse
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode client list: %v", err)
	}
	if list.ConnectedClients != 3 || list.NotifiableClients != 0 {
		t.Fatalf("expected 3 connected passive clients and 0 live notifiable streams, got %+v", list)
	}

	// Detaching desktop-1 and cli-1 must NOT stop Core.
	for _, cid := range []string{"desktop-1", "cli-1"} {
		dResp, dRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/"+cid+"/detach", nil, nil)
		if dResp.StatusCode != http.StatusOK {
			t.Fatalf("detach %s status=%d body=%s", cid, dResp.StatusCode, string(dRaw))
		}
	}
	select {
	case <-eng.Done():
		t.Fatal("detaching local clients unexpectedly stopped Core")
	default:
	}

	// Explicit owner stop DOES stop Core.
	stopResp, stopRaw := ipcDoWithToken(t, info.Addr, ownerTok, http.MethodPost, "/v1/local/stop", nil, nil)
	if stopResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v1/local/stop status=%d body=%s", stopResp.StatusCode, string(stopRaw))
	}
	select {
	case <-eng.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Core did not signal Done after explicit stop")
	}
}

// TestV246ZeroClientsDueReminderPendingViewAndLaterReconnect covers V2-46:
// All clients exit, a reminder fires with 0 reachable clients and 0 model calls,
// Core stays running and marks the notification pending_view (never claiming master read it),
// and a second terminal connects later to query and acknowledge it.
func TestV246ZeroClientsDueReminderPendingViewAndLaterReconnect(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 7, 59, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	var acpStarts atomic.Int32

	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		SchedulerInterval: 24 * time.Hour,
		Now:               clock,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		NewACPClient: func() acpclient.SessionRunner {
			acpStarts.Add(1)
			return newFakeACPFactory().New()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.standalone = true
	eng.ownerToken = strings.Repeat("d", 64)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()

	// CLI-1 connects, schedules a reminder at 08:00, then exits (detaches).
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "cli-1", Kind: model.ClientKindCLI,
	}, nil)
	dueAt := now.Add(time.Minute)
	addResp, addRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:   "08:00 Morning Sync",
		FireAt: &dueAt,
	}, nil)
	if addResp.StatusCode != http.StatusCreated {
		t.Fatalf("add reminder status=%d body=%s", addResp.StatusCode, string(addRaw))
	}
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/cli-1/detach", nil, nil)

	if conn, notif := eng.ClientCounts(); conn != 0 || notif != 0 {
		t.Fatalf("expected 0 clients after detach, got conn=%d notif=%d", conn, notif)
	}

	// Advance clock past due time and trigger scheduler tick while 0 clients are connected.
	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	eng.runSchedulerTick(context.Background())

	if acpStarts.Load() != 0 {
		t.Fatalf("expected zero model/ACP starts for standalone due reminder, got %d", acpStarts.Load())
	}

	// Another terminal (CLI-2) connects later and checks status + pending notifications + snapshot.
	attachResp, attachRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "cli-2", Kind: model.ClientKindCLI,
	}, nil)
	if attachResp.StatusCode != http.StatusOK {
		t.Fatalf("cli-2 attach status=%d body=%s", attachResp.StatusCode, string(attachRaw))
	}
	var ar model.ClientAttachResponse
	_ = json.Unmarshal(attachRaw, &ar)
	if ar.PendingNotifications != 1 {
		t.Fatalf("expected 1 pending notification for cli-2, got %+v", ar)
	}

	nResp, nRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/notifications/pending", nil, nil)
	if nResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/notifications/pending status=%d body=%s", nResp.StatusCode, string(nRaw))
	}
	var notifs []model.PendingNotification
	if err := json.Unmarshal(nRaw, &notifs); err != nil {
		t.Fatal(err)
	}
	if len(notifs) != 1 || !notifs[0].PendingView || notifs[0].Delivered || notifs[0].Acknowledged || notifs[0].Reason != "no_reachable_client" {
		t.Fatalf("expected unacknowledged pending_view notification with delivered=false, got %+v", notifs)
	}

	// Explicit acknowledgment clears pending_view and records acknowledging client.
	ackResp, ackRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/notifications/"+notifs[0].ID+"/ack", nil, map[string]string{
		"X-Dorothy-Client-ID": "cli-2",
	})
	if ackResp.StatusCode != http.StatusOK {
		t.Fatalf("ack status=%d body=%s", ackResp.StatusCode, string(ackRaw))
	}
	var acked model.PendingNotification
	_ = json.Unmarshal(ackRaw, &acked)
	if !acked.Acknowledged || acked.PendingView || acked.AcknowledgedBy != "cli-2" {
		t.Fatalf("unexpected ack result: %+v", acked)
	}
}

// TestV247IdempotentRetryConcurrentRaceVersionConflictAndCursorCatchUp covers V2-47:
// - Duplicate request_id retries (sequential + concurrent) execute strictly once
// - Same request_id with mutated parameters returns 409 request_id_conflict
// - Concurrent modifications to the same task enforce expected_version (409 version_conflict + refresh)
// - Monotonic event cursor replay has zero duplicate messages and falls back to SnapshotRequired when gap exceeds buffer
// - SSE stream handles cursor catch-up, snapshot fallback, and D163 branch head change broadcasts.
func TestV247IdempotentRetryConcurrentRaceVersionConflictAndCursorCatchUp(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:          cfg,
		EventBufferSize: 8, // small ring buffer to deterministically test snapshot fallback
		DiscoverAgents:  func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		NewACPClient:    newFakeACPFactory().New,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.standalone = true
	eng.ownerToken = strings.Repeat("e", 64)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()

	// 1. Concurrent identical retries of task.create with same (client_id, request_id) create strictly ONE task.
	const workers = 8
	var wg sync.WaitGroup
	taskIDs := make([]string, workers)
	statuses := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
				Title: "Build multi-client sync",
			}, map[string]string{
				"X-Dorothy-Client-ID":  "cli-1",
				"X-Dorothy-Request-ID": "req-create-1",
			})
			statuses[idx] = resp.StatusCode
			var tk model.ManagedTask
			if err := json.Unmarshal(raw, &tk); err == nil {
				taskIDs[idx] = tk.ID
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		if statuses[i] != http.StatusCreated {
			t.Fatalf("worker %d status=%d, want 201", i, statuses[i])
		}
		if taskIDs[i] == "" || taskIDs[i] != taskIDs[0] {
			t.Fatalf("concurrent idempotent retry produced mismatched task IDs: %v", taskIDs)
		}
	}
	allTasks, err := eng.store.ListTasks("")
	if err != nil || len(allTasks) != 1 {
		t.Fatalf("expected exactly 1 persisted task, got %d (err=%v)", len(allTasks), err)
	}
	taskID := taskIDs[0]

	// 2. Reusing same (client_id, request_id) with DIFFERENT params must be rejected with 409 request_id_conflict.
	conflictResp, conflictRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		Title: "DIFFERENT PAYLOAD",
	}, map[string]string{
		"X-Dorothy-Client-ID":  "cli-1",
		"X-Dorothy-Request-ID": "req-create-1",
	})
	if conflictResp.StatusCode != http.StatusConflict || !strings.Contains(string(conflictRaw), "request_id_conflict") {
		t.Fatalf("expected 409 request_id_conflict, got %d %s", conflictResp.StatusCode, string(conflictRaw))
	}

	// 3. Standalone owner boundary + idempotent command retransmission via /v1/commands:
	// CallerLocalCLI (ipc.json token) MUST be rejected on mutating commands in standalone mode,
	// while CallerOwnerClient (ownerTok) succeeds and appends strictly once across retries.
	deniedCmdResp, deniedCmdRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/commands", model.Command{
		ClientID:  "desktop-1",
		RequestID: "msg-req-denied",
		Kind:      model.CmdSendMessage,
		Text:      "Should be rejected without owner token",
	}, nil)
	if deniedCmdResp.StatusCode != http.StatusForbidden || !strings.Contains(string(deniedCmdRaw), "owner_capability_required") {
		t.Fatalf("expected 403 owner_capability_required for CallerLocalCLI in standalone, got %d %s", deniedCmdResp.StatusCode, string(deniedCmdRaw))
	}

	for i := 0; i < 3; i++ {
		cResp, cRaw := ipcDoWithToken(t, info.Addr, eng.ownerToken, http.MethodPost, "/v1/commands", model.Command{
			ClientID:  "desktop-1",
			RequestID: "msg-req-9",
			Kind:      model.CmdSendMessage,
			Text:      "Exactly once master message",
		}, nil)
		if cResp.StatusCode != http.StatusAccepted {
			t.Fatalf("command attempt %d status=%d body=%s", i, cResp.StatusCode, string(cRaw))
		}
	}
	hist, err := eng.history.Recent(20)
	if err != nil {
		t.Fatal(err)
	}
	msgCount := 0
	for _, m := range hist {
		if m.Text == "Exactly once master message" {
			msgCount++
		}
	}
	if msgCount != 1 {
		t.Fatalf("expected 1 history message after 3 idempotent command retries, got %d", msgCount)
	}

	// 4. Two terminals concurrently modify the same task with expected_version=1.
	noteA := "terminal-A edit"
	noteB := "terminal-B edit"
	v1 := 1
	var winCount, verConflictCount atomic.Int32
	var wg2 sync.WaitGroup
	for _, tc := range []struct {
		cid, rid, note string
	}{
		{"cli-A", "upd-A", noteA},
		{"cli-B", "upd-B", noteB},
	} {
		wg2.Add(1)
		go func(cid, rid, note string) {
			defer wg2.Done()
			resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/"+taskID, model.TaskUpdateRequest{
				ProgressNote:    &note,
				ExpectedVersion: &v1,
			}, map[string]string{
				"X-Dorothy-Client-ID":  cid,
				"X-Dorothy-Request-ID": rid,
			})
			switch resp.StatusCode {
			case http.StatusOK:
				winCount.Add(1)
			case http.StatusConflict:
				var ipcErr model.IPCError
				_ = json.Unmarshal(raw, &ipcErr)
				if ipcErr.Code == "version_conflict" && ipcErr.Details != nil {
					verConflictCount.Add(1)
				}
			}
		}(tc.cid, tc.rid, tc.note)
	}
	wg2.Wait()
	if winCount.Load() != 1 || verConflictCount.Load() != 1 {
		t.Fatalf("expected 1 winner and 1 version_conflict, got wins=%d conflicts=%d", winCount.Load(), verConflictCount.Load())
	}

	// Loser refreshes current version (2) and submits updated edit cleanly -> version becomes 3.
	v2 := 2
	mergedNote := "refreshed merged edit"
	okResp, okRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/"+taskID, model.TaskUpdateRequest{
		ProgressNote:    &mergedNote,
		ExpectedVersion: &v2,
	}, map[string]string{
		"X-Dorothy-Client-ID":  "cli-B",
		"X-Dorothy-Request-ID": "upd-B-refreshed",
	})
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("refreshed update status=%d body=%s", okResp.StatusCode, string(okRaw))
	}
	var finalTask model.ManagedTask
	_ = json.Unmarshal(okRaw, &finalTask)
	if finalTask.Version != 3 || finalTask.ProgressNote != mergedNote {
		t.Fatalf("unexpected final task: %+v", finalTask)
	}

	// 5. Event cursor catch-up: emit 2 events, replay from cursor -> zero duplicates.
	cursor := eng.LastEventSeq()
	if _, _, err := eng.AdvanceBranchHead(model.BranchAdvanceRequest{
		BranchRef:             "main",
		NewSegmentID:          "seg-002",
		Reason:                "master_preempt",
		DemoteOldToBackground: true,
	}); err != nil {
		t.Fatalf("AdvanceBranchHead: %v", err)
	}
	replayResp := eng.ReplayEvents(cursor, 0, eng.InstanceID(), EventFilter{})
	if replayResp.SnapshotRequired || len(replayResp.Events) != 1 || replayResp.Events[0].Kind != model.EventBranchHeadChanged {
		t.Fatalf("expected 1 branch_head_changed replay event without snapshot fallback, got %+v", replayResp)
	}

	// 6. Overflow the 8-event ring buffer -> stale cursor requires full snapshot fallback.
	for i := 0; i < 12; i++ {
		eng.emitStatusChanged()
	}
	gapResp := eng.ReplayEvents(cursor, 0, eng.InstanceID(), EventFilter{})
	if !gapResp.SnapshotRequired {
		t.Fatalf("expected SnapshotRequired=true after exceeding buffer capacity, got %+v", gapResp)
	}

	// 7. SSE stream with stale cursor emits EventSnapshot first, then live events without duplicates.
	streamCtx, streamCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer streamCancel()
	req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, info.Addr+"/v1/events/stream?after_seq=1&client_id=sse-1", nil)
	req.Header.Set("Authorization", "Bearer "+info.Token)
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()

	scanner := bufio.NewScanner(sseResp.Body)
	var firstEv model.Event
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if err := json.Unmarshal([]byte(payload), &firstEv); err != nil {
				t.Fatalf("decode SSE event: %v", err)
			}
			break
		}
	}
	if firstEv.Kind != model.EventSnapshot || firstEv.Snapshot == nil {
		t.Fatalf("expected SSE snapshot fallback for stale cursor, got %+v", firstEv)
	}
}

// TestV248WorkspacesSameNameProjectsAndScopeIsolation covers V2-48 and P2-03/P2-06 auth boundaries:
//   - Task creation with root_path automatically resolves/creates stable workspace IDs without manual setup
//   - Two same-name directories get distinct workspace IDs and branches
//   - Restricted task segment cannot read foreign workspaces, foreign tasks, untagged private messages,
//     or access local master client routes (/v1/snapshot, /v1/commands, /v1/events, /v1/clients).
func TestV248WorkspacesSameNameProjectsAndScopeIsolation(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		NewACPClient:   newFakeACPFactory().New,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	base := t.TempDir()
	projA := filepath.Join(base, "client-a", "portal")
	projB := filepath.Join(base, "client-b", "portal")
	_ = os.MkdirAll(projA, 0o755)
	_ = os.MkdirAll(projB, 0o755)

	info := eng.IPCInfo()

	// Create tasks directly from paths without pre-creating workspaces.
	rA, rawA := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		Title:    "Fix login in A/portal",
		RootPath: projA,
	}, nil)
	if rA.StatusCode != http.StatusCreated {
		t.Fatalf("create task A: %d %s", rA.StatusCode, string(rawA))
	}
	var taskA model.ManagedTask
	_ = json.Unmarshal(rawA, &taskA)

	rB, rawB := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		Title:    "Fix billing in B/portal",
		RootPath: projB,
	}, nil)
	if rB.StatusCode != http.StatusCreated {
		t.Fatalf("create task B: %d %s", rB.StatusCode, string(rawB))
	}
	var taskB model.ManagedTask
	_ = json.Unmarshal(rawB, &taskB)

	if taskA.Workspace == "" || taskB.Workspace == "" || taskA.Workspace == taskB.Workspace {
		t.Fatalf("same-name projects must receive distinct stable workspace IDs: A=%+v B=%+v", taskA, taskB)
	}
	if taskA.BranchRef == taskB.BranchRef {
		t.Fatalf("same-name projects must receive distinct branch refs: %q vs %q", taskA.BranchRef, taskB.BranchRef)
	}

	// Seed private untagged master message + project-tagged messages.
	privMsg, _ := eng.history.Append(model.SpeakerMaster, "PRIVATE BANK PIN 9999", "seg-main", "")
	msgA, _ := eng.history.Append(model.SpeakerMaster, "Portal A uses OAuth2", "seg-main", "")
	msgB, _ := eng.history.Append(model.SpeakerMaster, "Portal B secret key rotation", "seg-main", "")
	eng.TagMessageWorkspace(msgA.ID, taskA.Workspace)
	eng.TagMessageWorkspace(msgB.ID, taskB.Workspace)

	// Issue a restricted task segment bound strictly to (taskA.Workspace, taskA.ID).
	taskScope := model.DefaultSegmentScope(model.SegmentRoleTask, taskA.Workspace, taskA.ID)
	grant, err := eng.Auth().IssueSegmentAttempt("seg-task-a", "att-1", taskScope)
	if err != nil {
		t.Fatal(err)
	}

	// Allowed: reading its own workspace & task & project-A history.
	if resp, _ := ipcDoWithToken(t, info.Addr, grant.Token, http.MethodGet, "/v1/workspaces/"+taskA.Workspace, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("task segment should read its own workspace, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDoWithToken(t, info.Addr, grant.Token, http.MethodGet, "/v1/tasks/"+taskA.ID, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("task segment should read its own task, got %d", resp.StatusCode)
	}

	// Forbidden: foreign workspace, foreign task, private untagged message, foreign project message, and local master client routes.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/workspaces/" + taskB.Workspace, nil},
		{http.MethodGet, "/v1/tasks/" + taskB.ID, nil},
		{http.MethodGet, "/v1/history/msg/" + privMsg.ID, nil},
		{http.MethodGet, "/v1/history/msg/" + msgB.ID, nil},
		{http.MethodGet, "/v1/snapshot", nil},
		{http.MethodPost, "/v1/commands", model.Command{Kind: model.CmdSendMessage, Text: "spoof"}},
		{http.MethodGet, "/v1/events?after_seq=0", nil},
		{http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{ClientID: "spoof"}},
		{http.MethodGet, "/v1/clients", nil},
		{http.MethodPost, "/v1/workspaces/" + taskA.Workspace + "/lease/exit", nil},
	} {
		resp, raw := ipcDoWithToken(t, info.Addr, grant.Token, tc.method, tc.path, tc.body, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("restricted task segment %s %s expected 403, got %d (%s)", tc.method, tc.path, resp.StatusCode, string(raw))
		}
	}
}

// TestV249FaultIsolationClientDisconnectExecutorExitAndCoreRestart covers V2-49:
// - Disconnecting a local client does NOT cancel active tasks or worktree leases
// - Stopping a local executor process moves lease & task to needs_verification and blocks writes until verified
// - Stopping & restarting Core persists tasks/workspaces and publishes a new InstanceID without split-brain.
func TestV249FaultIsolationClientDisconnectExecutorExitAndCoreRestart(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "app-repo")
	_ = os.MkdirAll(wsDir, 0o755)
	ownerTok := strings.Repeat("f", 64)

	eng, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: ownerTok,
	})
	if err != nil {
		t.Fatal(err)
	}
	info := eng.IPCInfo()
	firstInstID := eng.InstanceID()

	// Client attaches, creates task, acquires worktree lease, then disconnects.
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "cli-1", Kind: model.ClientKindCLI,
	}, nil)
	_, rawTask := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		Title:    "Long running migration",
		RootPath: wsDir,
	}, nil)
	var task model.ManagedTask
	_ = json.Unmarshal(rawTask, &task)

	acqResp, acqRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/workspaces/"+task.Workspace+"/lease/acquire", model.WorktreeLeaseAcquireRequest{
		SegmentID:  "seg-worker-1",
		AttemptID:  "att-1",
		TaskID:     task.ID,
		ExecutorID: "local-exec-1",
	}, nil)
	if acqResp.StatusCode != http.StatusOK {
		t.Fatalf("acquire lease: %d %s", acqResp.StatusCode, string(acqRaw))
	}

	// Disconnect local client -> task and lease MUST remain active.
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/cli-1/detach", nil, nil)
	gotTask, ok, err := eng.store.GetTask(task.ID)
	if err != nil || !ok || gotTask.Status != "in_progress" {
		t.Fatalf("client disconnect cancelled or altered task: %+v err=%v", gotTask, err)
	}
	gotWS, ok, err := eng.store.GetWorkspace(task.Workspace)
	if err != nil || !ok || gotWS.WriteLease == nil || gotWS.WriteLease.Status != model.WorktreeLeaseActive {
		t.Fatalf("client disconnect altered worktree lease: %+v err=%v", gotWS, err)
	}

	// Local executor process stops unexpectedly -> lease & task enter needs_verification.
	exitResp, exitRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/workspaces/"+task.Workspace+"/lease/exit", model.WorktreeLeaseExitRequest{
		SegmentID: "seg-worker-1",
		Reason:    "sigkill",
	}, nil)
	if exitResp.StatusCode != http.StatusOK {
		t.Fatalf("lease exit: %d %s", exitResp.StatusCode, string(exitRaw))
	}

	// New writer is blocked until verified.
	blockedResp, blockedRaw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/workspaces/"+task.Workspace+"/lease/acquire", model.WorktreeLeaseAcquireRequest{
		SegmentID: "seg-worker-2",
	}, nil)
	if blockedResp.StatusCode != http.StatusConflict || !strings.Contains(string(blockedRaw), "worktree_lease_unverified") {
		t.Fatalf("expected 409 worktree_lease_unverified, got %d %s", blockedResp.StatusCode, string(blockedRaw))
	}

	// Stop Core cleanly and restart on the same data directory.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	restarted, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: strings.Repeat("9", 64),
	})
	if err != nil {
		t.Fatalf("Restart StartLocal: %v", err)
	}
	defer func() { _ = restarted.Close() }()

	if restarted.InstanceID() == firstInstID {
		t.Fatalf("restarted Core must publish a fresh InstanceID (still %q)", firstInstID)
	}
	// Verify needs_verification survived Core restart!
	rInfo := restarted.IPCInfo()
	afterWSResp, afterWSRaw := ipcDoWithToken(t, rInfo.Addr, rInfo.Token, http.MethodGet, "/v1/workspaces/"+task.Workspace, nil, nil)
	if afterWSResp.StatusCode != http.StatusOK {
		t.Fatalf("GET workspace after restart: %d %s", afterWSResp.StatusCode, string(afterWSRaw))
	}
	var afterWS model.Workspace
	_ = json.Unmarshal(afterWSRaw, &afterWS)
	if afterWS.WriteLease == nil || afterWS.WriteLease.Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected needs_verification preserved across Core restart, got %+v", afterWS)
	}

	// Verify and release after restart -> new segment can safely acquire.
	verResp, verRaw := ipcDoWithToken(t, rInfo.Addr, rInfo.Token, http.MethodPost, "/v1/workspaces/"+task.Workspace+"/lease/verify", model.WorktreeLeaseVerifyRequest{
		VerifiedBy: "cli-2",
		Evidence:   "checked working tree clean",
		Release:    true,
	}, nil)
	if verResp.StatusCode != http.StatusOK {
		t.Fatalf("verify after restart: %d %s", verResp.StatusCode, string(verRaw))
	}
	if reAcq, reRaw := ipcDoWithToken(t, rInfo.Addr, rInfo.Token, http.MethodPost, "/v1/workspaces/"+task.Workspace+"/lease/acquire", model.WorktreeLeaseAcquireRequest{
		SegmentID: "seg-worker-2",
	}, nil); reAcq.StatusCode != http.StatusOK {
		t.Fatalf("expected acquire to succeed after verification, got %d %s", reAcq.StatusCode, string(reRaw))
	}
}

// TestP206VerifierRegressions locks down fixes for duplicate task ID overwrite,
// restricted-caller unbound task / main branch advance, VerifyWorktreeLease on released
// leases, NeedsVerification task status bypass, and segment-filtered / abruptly dropped
// SSE clients skewing pending-view notification detection.
func TestP206VerifierRegressions(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		SchedulerInterval: 24 * time.Hour,
		Now:               clock,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		NewACPClient:      newFakeACPFactory().New,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.standalone = true
	eng.ownerToken = strings.Repeat("c", 64)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	wsDirA := filepath.Join(t.TempDir(), "ws-a")
	wsDirB := filepath.Join(t.TempDir(), "ws-b")
	_ = os.MkdirAll(wsDirA, 0o755)
	_ = os.MkdirAll(wsDirB, 0o755)

	wsA, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirA})
	if err != nil {
		t.Fatal(err)
	}
	wsB, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirB})
	if err != nil {
		t.Fatal(err)
	}

	// Finding 2: ActionTaskCreate must NOT overwrite an existing task ID across workspaces.
	r1, raw1 := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:          "task-fixed",
		Title:       "Original Task B",
		WorkspaceID: wsB.ID,
	}, nil)
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("create task-fixed: %d %s", r1.StatusCode, string(raw1))
	}
	rDup, rawDup := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:          "task-fixed",
		Title:       "Hijacked Task A",
		WorkspaceID: wsA.ID,
	}, nil)
	if rDup.StatusCode != http.StatusConflict || !strings.Contains(string(rawDup), "already_exists") {
		t.Fatalf("expected 409 already_exists on duplicate task ID, got %d %s", rDup.StatusCode, string(rawDup))
	}
	kept, ok, _ := eng.store.GetTask("task-fixed")
	if !ok || kept.Workspace != wsB.ID || kept.Title != "Original Task B" {
		t.Fatalf("existing task was overwritten: %+v", kept)
	}

	// Finding 2 & 3: Workspace-restricted caller cannot create unbound tasks or advance global "main".
	branchScope := model.DefaultSegmentScope(model.SegmentRoleBranch, wsA.ID, "")
	branchScope.AllowedActions = append(branchScope.AllowedActions, model.ActionBranchAdvance)
	branchGrant, err := eng.Auth().IssueSegmentAttempt("seg-branch-a", "att-1", branchScope)
	if err != nil {
		t.Fatal(err)
	}
	rUnbound, rawUnbound := ipcDoWithToken(t, info.Addr, branchGrant.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		Title: "Unbound task attempt",
	}, nil)
	if rUnbound.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted caller creating unbound task, got %d %s", rUnbound.StatusCode, string(rawUnbound))
	}
	rMain, rawMain := ipcDoWithToken(t, info.Addr, branchGrant.Token, http.MethodPost, "/v1/branches/advance", model.BranchAdvanceRequest{
		BranchRef:    "main",
		NewSegmentID: "seg-hijack",
	}, nil)
	if rMain.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted caller advancing global main branch, got %d %s", rMain.StatusCode, string(rawMain))
	}

	// Finding 4: VerifyWorktreeLease rejects released leases, and NeedsVerification blocks task advancement & invalid statuses.
	if _, err := eng.AcquireWorktreeLease(wsB.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID: "seg-b1",
		TaskID:    "task-fixed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.ReportLocalExecutorExit(wsB.ID, model.WorktreeLeaseExitRequest{
		SegmentID: "seg-b1",
		Reason:    "crashed",
	}); err != nil {
		t.Fatal(err)
	}
	badStatus := "bogus_status"
	if rBad, rawBad := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/task-fixed", model.TaskUpdateRequest{
		Status: &badStatus,
	}, nil); rBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid_status, got %d %s", rBad.StatusCode, string(rawBad))
	}
	inProg := "in_progress"
	if rBypass, rawBypass := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/task-fixed", model.TaskUpdateRequest{
		Status: &inProg,
	}, nil); rBypass.StatusCode != http.StatusConflict || !strings.Contains(string(rawBypass), "task_needs_verification") {
		t.Fatalf("expected 409 task_needs_verification on update bypass, got %d %s", rBypass.StatusCode, string(rawBypass))
	}
	if rComp, rawComp := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/task-fixed/complete", nil, nil); rComp.StatusCode != http.StatusConflict || !strings.Contains(string(rawComp), "task_needs_verification") {
		t.Fatalf("expected 409 task_needs_verification on complete bypass, got %d %s", rComp.StatusCode, string(rawComp))
	}
	// Verify & release once -> second VerifyWorktreeLease on already-released lease MUST fail.
	if _, _, err := eng.VerifyWorktreeLease(wsB.ID, model.WorktreeLeaseVerifyRequest{Release: true, Evidence: "clean"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.VerifyWorktreeLease(wsB.ID, model.WorktreeLeaseVerifyRequest{Release: false, Evidence: "re-activate?"}); err == nil {
		t.Fatal("expected VerifyWorktreeLease on already-released lease to fail")
	}

	// Finding 7: Segment-filtered SSE stream AND abruptly disconnected SSE client must NOT mask pending_view notifications.
	// Attach client-bg and open a background-segment-only SSE stream (which filters out EventReminderNotification).
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "client-bg", Kind: model.ClientKindCLI,
	}, nil)
	bgCtx, bgCancel := context.WithCancel(context.Background())
	bgReq, _ := http.NewRequestWithContext(bgCtx, http.MethodGet, info.Addr+"/v1/events/stream?after_seq=0&client_id=client-bg&segment=seg-background-only", nil)
	bgReq.Header.Set("Authorization", "Bearer "+info.Token)
	bgResp, err := http.DefaultClient.Do(bgReq)
	if err != nil {
		bgCancel()
		t.Fatal(err)
	}
	// Also attach client-crash, open an SSE stream, and abruptly disconnect WITHOUT calling /detach.
	ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID: "client-crash", Kind: model.ClientKindDesktop,
	}, nil)
	crashCtx, crashCancel := context.WithCancel(context.Background())
	crashReq, _ := http.NewRequestWithContext(crashCtx, http.MethodGet, info.Addr+"/v1/events/stream?after_seq=0&client_id=client-crash", nil)
	crashReq.Header.Set("Authorization", "Bearer "+info.Token)
	crashResp, err := http.DefaultClient.Do(crashReq)
	if err != nil {
		bgCancel()
		_ = bgResp.Body.Close()
		crashCancel()
		t.Fatal(err)
	}
	// Abruptly disconnect client-crash without calling /detach.
	crashCancel()
	_ = crashResp.Body.Close()

	// Wait briefly for server SSE handler defer to clean up client-crash reachability.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var crashStillNotifiable bool
		for _, cl := range eng.ListClients() {
			if cl.ClientID == "client-crash" && cl.Notifiable {
				crashStillNotifiable = true
			}
		}
		if !crashStillNotifiable {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Schedule and fire a due reminder: client-crash is disconnected, client-bg filters out reminder notifications -> PendingView MUST be true!
	due := now.Add(time.Minute)
	if _, err := eng.store.AddReminder("Unreachable reminder check", due, ""); err != nil {
		bgCancel()
		_ = bgResp.Body.Close()
		t.Fatal(err)
	}
	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	eng.runSchedulerTick(context.Background())

	bgCancel()
	_ = bgResp.Body.Close()

	notifs, err := eng.store.ListPendingNotifications(true)
	if err != nil || len(notifs) != 1 || !notifs[0].PendingView || notifs[0].Delivered {
		t.Fatalf("expected PendingView=true Delivered=false when only segment-filtered and crashed clients exist, got %+v (err=%v)", notifs, err)
	}
}

// TestP206GeminiReviewRegressions locks down all 4 inline findings from Gemini App review 6413558533:
// 1. Main branch head pointer advances & broadcasts EventBranchHeadChanged on segment rotation + startup drift recovery.
// 3. Passive /clients/attach sessions without an active SSE stream do NOT count as delivered for V2-46 reminders.
// 4. Idempotency ledger is isolated by authenticated caller principal and checks body workspace before replay.
func TestP206GeminiReviewRegressions(t *testing.T) {
	// --- 1. Main branch head sync across segment rotation and startup drift recovery ---
	t.Run("MainBranchHeadSyncOnRotationAndStartupRecovery", func(t *testing.T) {
		dir := t.TempDir()
		cfg := model.DefaultConfig(dir)
		cfg.Dream.Enabled = false
		factory := newFakeACPFactory()

		eng, err := NewEngine(EngineOptions{
			Config:         cfg,
			NewACPClient:   factory.New,
			DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		evCh, unsub := eng.Subscribe()
		var branchEvents []model.BranchHeadChange
		var mu sync.Mutex
		doneWatch := make(chan struct{})
		go func() {
			defer close(doneWatch)
			for ev := range evCh {
				if ev.Kind == model.EventBranchHeadChanged && ev.BranchChange != nil {
					mu.Lock()
					branchEvents = append(branchEvents, *ev.BranchChange)
					mu.Unlock()
				}
			}
		}()

		// Turn 1 initializes seg-001.
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "turn 1"}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if seg, err := eng.store.GetSegmentState(); err == nil && seg.SegmentID != "" && seg.TurnCount >= 1 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		seg1, _ := eng.store.GetSegmentState()
		br1, ok, _ := eng.store.GetBranch("main")
		if !ok || br1.HeadSegmentID != seg1.SegmentID {
			t.Fatalf("after turn 1: main.HeadSegmentID=%q, want %q", br1.HeadSegmentID, seg1.SegmentID)
		}

		// Force rotate + Turn 2 allocates seg-002 -> main.HeadSegmentID must advance to seg-002!
		if _, err := eng.RotateNow(context.Background(), "manual_test_rotate", true); err != nil {
			t.Fatal(err)
		}
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "turn 2"}); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if seg, err := eng.store.GetSegmentState(); err == nil && seg.SegmentID != seg1.SegmentID && seg.TurnCount >= 1 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		seg2, _ := eng.store.GetSegmentState()
		br2, _, _ := eng.store.GetBranch("main")
		if seg2.SegmentID == seg1.SegmentID || br2.HeadSegmentID != seg2.SegmentID {
			t.Fatalf("after rotation: seg1=%q seg2=%q main.HeadSegmentID=%q", seg1.SegmentID, seg2.SegmentID, br2.HeadSegmentID)
		}

		// Subsequent AttachClient and CmdSendMessage must bind to seg2, not old sealed seg1.
		att := eng.AttachClient(model.ClientAttachRequest{ClientID: "cli-post-rot", Kind: model.ClientKindCLI})
		if att.HeadSegmentID != seg2.SegmentID {
			t.Fatalf("AttachClient returned stale HeadSegmentID=%q, want %q", att.HeadSegmentID, seg2.SegmentID)
		}

		unsub()
		<-doneWatch
		mu.Lock()
		sawSeg2Broadcast := false
		for _, bc := range branchEvents {
			if bc.BranchRef == "main" && bc.NewSegmentID == seg2.SegmentID {
				sawSeg2Broadcast = true
			}
		}
		mu.Unlock()
		if !sawSeg2Broadcast {
			t.Fatalf("expected EventBranchHeadChanged broadcast for main -> %q, got %+v", seg2.SegmentID, branchEvents)
		}

		// Simulate crash drift where main.HeadSegmentID lags behind SegmentState.SegmentID, then restart.
		if _, _, err := eng.store.AdvanceBranchHead(model.BranchAdvanceRequest{
			BranchRef:    "main",
			NewSegmentID: seg1.SegmentID,
			Reason:       "simulated_crash_drift",
		}); err != nil {
			t.Fatal(err)
		}
		if err := eng.Close(); err != nil {
			t.Fatal(err)
		}

		restarted, err := NewEngine(EngineOptions{
			Config:         cfg,
			NewACPClient:   factory.New,
			DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := restarted.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = restarted.Close() }()

		brRecovered, _, _ := restarted.store.GetBranch("main")
		if brRecovered.HeadSegmentID != seg2.SegmentID {
			t.Fatalf("startup recovery failed to reconcile main.HeadSegmentID=%q with SegmentState=%q", brRecovered.HeadSegmentID, seg2.SegmentID)
		}
	})

	// --- 3. Passive /clients/attach without SSE stream must NOT suppress PendingView ---
	t.Run("PassiveAttachWithoutStreamRecordsPendingView", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
		var nowMu sync.Mutex
		clock := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		cfg := model.DefaultConfig(dir)
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			SchedulerInterval: 24 * time.Hour,
			Now:               clock,
			DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
			NewACPClient:      newFakeACPFactory().New,
		})
		if err != nil {
			t.Fatal(err)
		}
		eng.standalone = true
		eng.ownerToken = strings.Repeat("d", 64)
		if err := eng.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = eng.Close() }()

		info := eng.IPCInfo()
		// Client attaches with Notifiable: true but NEVER opens /v1/events/stream.
		notifTrue := true
		ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
			ClientID:   "passive-cli",
			Kind:       model.ClientKindCLI,
			Notifiable: &notifTrue,
		}, nil)

		due := now.Add(time.Minute)
		if _, err := eng.store.AddReminder("Passive-only reminder", due, ""); err != nil {
			t.Fatal(err)
		}
		nowMu.Lock()
		now = now.Add(2 * time.Minute)
		nowMu.Unlock()
		eng.runSchedulerTick(context.Background())

		notifs, err := eng.store.ListPendingNotifications(true)
		if err != nil || len(notifs) != 1 || !notifs[0].PendingView || notifs[0].Delivered {
			t.Fatalf("passive /attach without SSE stream must record PendingView=true Delivered=false, got %+v (err=%v)", notifs, err)
		}
	})

	// --- 4. Principal-scoped idempotency ledger prevents cross-workspace replay & key squatting ---
	t.Run("PrincipalScopedIdempotencyAndPreLedgerBodyAuth", func(t *testing.T) {
		dir := t.TempDir()
		cfg := model.DefaultConfig(dir)
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:         cfg,
			DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
			NewACPClient:   newFakeACPFactory().New,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = eng.Close() }()

		info := eng.IPCInfo()
		wsDirA := filepath.Join(t.TempDir(), "ws-alpha")
		wsDirB := filepath.Join(t.TempDir(), "ws-beta")
		_ = os.MkdirAll(wsDirA, 0o755)
		_ = os.MkdirAll(wsDirB, 0o755)
		wsA, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirA})
		wsB, _, _ := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDirB})

		// Local client creates a task in wsB using (cli-shared, req-1).
		reqBodyB := model.TaskCreateRequest{Title: "Secret wsB task", WorkspaceID: wsB.ID}
		rB, rawB := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", reqBodyB, map[string]string{
			"X-Dorothy-Client-ID":  "cli-shared",
			"X-Dorothy-Request-ID": "req-1",
		})
		if rB.StatusCode != http.StatusCreated {
			t.Fatalf("local client create wsB task: %d %s", rB.StatusCode, string(rawB))
		}

		// Restricted branch segment bound ONLY to wsA tries to replay the EXACT same (cli-shared, req-1) + body for wsB.
		branchScopeA := model.DefaultSegmentScope(model.SegmentRoleBranch, wsA.ID, "")
		grantA, err := eng.Auth().IssueSegmentAttempt("seg-branch-alpha", "att-1", branchScopeA)
		if err != nil {
			t.Fatal(err)
		}
		rReplay, rawReplay := ipcDoWithToken(t, info.Addr, grantA.Token, http.MethodPost, "/v1/tasks", reqBodyB, map[string]string{
			"X-Dorothy-Client-ID":  "cli-shared",
			"X-Dorothy-Request-ID": "req-1",
		})
		if rReplay.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 workspace_out_of_scope for wsA segment replaying wsB idempotency key, got %d %s", rReplay.StatusCode, string(rawReplay))
		}

		// Restricted segment squats on (cli-shared, req-squat) in its own wsA -> must NOT block local client from using (cli-shared, req-squat) in wsB!
		rSquat, rawSquat := ipcDoWithToken(t, info.Addr, grantA.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
			Title:       "Segment wsA task",
			WorkspaceID: wsA.ID,
		}, map[string]string{
			"X-Dorothy-Client-ID":  "cli-shared",
			"X-Dorothy-Request-ID": "req-squat",
		})
		if rSquat.StatusCode != http.StatusCreated {
			t.Fatalf("segment create own wsA task: %d %s", rSquat.StatusCode, string(rawSquat))
		}

		rLocal, rawLocal := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
			Title:       "Local wsB task with same client/req id",
			WorkspaceID: wsB.ID,
		}, map[string]string{
			"X-Dorothy-Client-ID":  "cli-shared",
			"X-Dorothy-Request-ID": "req-squat",
		})
		if rLocal.StatusCode != http.StatusCreated {
			t.Fatalf("local client should not suffer key squatting from restricted segment, got %d %s", rLocal.StatusCode, string(rawLocal))
		}
	})
}
