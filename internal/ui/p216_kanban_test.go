package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/acpclient"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

// --- Deterministic P2-16 test doubles (D158, Windows-compatible) ---

type p216Clock struct {
	mu  sync.RWMutex
	now time.Time
}

func newP216Clock(t time.Time) *p216Clock { return &p216Clock{now: t} }

func (c *p216Clock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *p216Clock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *p216Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type p216EngineGateway struct {
	eng *core.Engine
}

func (g *p216EngineGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	resp, execErr := g.eng.ExecuteAction(ctx, caller, req)
	if execErr != nil {
		return model.ActionInvokeResponse{}, &KanbanActionError{
			Status:  execErr.Status,
			Code:    execErr.Code,
			Message: execErr.Message,
			Details: execErr.Details,
		}
	}
	return resp, nil
}

func (g *p216EngineGateway) RefreshExternalTask(ctx context.Context, caller model.CallerIdentity, taskID string) (model.ManagedTask, error) {
	task, execErr := g.eng.RefreshExternalTask(ctx, caller, taskID)
	if execErr != nil {
		return model.ManagedTask{}, &KanbanActionError{
			Status:  execErr.Status,
			Code:    execErr.Code,
			Message: execErr.Message,
			Details: execErr.Details,
		}
	}
	return task, nil
}

type p216ExternalClient struct {
	mu          sync.Mutex
	queryCalls  []model.ExternalTaskRef
	cancelCalls []model.ExternalTaskRef
	onQuery     func(ctx context.Context, ref model.ExternalTaskRef) (core.ExternalTaskState, error)
	onCancel    func(ctx context.Context, ref model.ExternalTaskRef) (core.ExternalCancelResult, error)
}

func (m *p216ExternalClient) QueryExternalTask(ctx context.Context, ref model.ExternalTaskRef) (core.ExternalTaskState, error) {
	m.mu.Lock()
	m.queryCalls = append(m.queryCalls, ref)
	fn := m.onQuery
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, ref)
	}
	return core.ExternalTaskState{RemoteStatus: "in_progress"}, nil
}

func (m *p216ExternalClient) CancelExternalTask(ctx context.Context, ref model.ExternalTaskRef) (core.ExternalCancelResult, error) {
	m.mu.Lock()
	m.cancelCalls = append(m.cancelCalls, ref)
	fn := m.onCancel
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, ref)
	}
	return core.ExternalCancelResult{ConfirmedCancelled: true, RemoteStatus: "cancelled", Evidence: "remote_cancelled"}, nil
}

func (m *p216ExternalClient) CancelCalls() []model.ExternalTaskRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.ExternalTaskRef, len(m.cancelCalls))
	copy(out, m.cancelCalls)
	return out
}

type p216BlockingACPFactory struct {
	starts      atomic.Int64
	prompts     atomic.Int64
	disableAll  atomic.Bool
	promptStart chan struct{}
	promptGate  chan struct{}
}

func (f *p216BlockingACPFactory) New() acpclient.SessionRunner {
	return &p216BlockingACPRunner{factory: f}
}

type p216BlockingACPRunner struct {
	factory *p216BlockingACPFactory
	alive   atomic.Bool
}

func (r *p216BlockingACPRunner) Start(context.Context, acpclient.StartOptions) error {
	r.factory.starts.Add(1)
	if r.factory.disableAll.Load() {
		return errors.New("all models disabled")
	}
	r.alive.Store(true)
	return nil
}

func (r *p216BlockingACPRunner) NewSession(context.Context, string, string, string) (string, error) {
	if r.factory.disableAll.Load() {
		return "", errors.New("all models disabled")
	}
	return fmt.Sprintf("acp-p216-sess-%d", r.factory.starts.Add(1)), nil
}

func (r *p216BlockingACPRunner) RestoreSession(context.Context, string, string, string, string) (string, error) {
	if r.factory.disableAll.Load() {
		return "", errors.New("all models disabled")
	}
	return "acp-p216-sess", nil
}

func (r *p216BlockingACPRunner) Prompt(ctx context.Context, _ string, _ string, _ func(model.TurnEvent)) (string, error) {
	r.factory.prompts.Add(1)
	if r.factory.disableAll.Load() {
		return "", errors.New("all models disabled")
	}
	if r.factory.promptStart != nil {
		select {
		case r.factory.promptStart <- struct{}{}:
		default:
		}
	}
	if r.factory.promptGate != nil {
		select {
		case <-r.factory.promptGate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "model turn completed", nil
}

func (r *p216BlockingACPRunner) Cancel(context.Context, string) error { return nil }
func (r *p216BlockingACPRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{}
}
func (r *p216BlockingACPRunner) Alive() bool { return r.alive.Load() }
func (r *p216BlockingACPRunner) Close() error {
	r.alive.Store(false)
	return nil
}

type p216MockJudge struct{}

func (p216MockJudge) JudgeTakeover(_ context.Context, in core.DotTakeoverJudgmentInput) (core.DotTakeoverDecision, error) {
	if len(in.EligibleCombos) == 0 {
		return core.DotTakeoverDecision{Proceed: false, WaitingReason: "no_eligible_combo"}, nil
	}
	return core.DotTakeoverDecision{
		Proceed: true,
		Harness: in.EligibleCombos[0].Harness,
		Model:   in.EligibleCombos[0].Model,
		Reason:  "dot_selected_backup_harness",
	}, nil
}

func startP216Engine(t *testing.T, dataDir string, clk *p216Clock, acpFactory *p216BlockingACPFactory, schedInterval time.Duration, mutCfg ...func(*model.AppConfig)) *core.Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.WorkspaceDir = filepath.Join(dataDir, "workspace")
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "claude-sonnet"
	for _, fn := range mutCfg {
		if fn != nil {
			fn(&cfg)
		}
	}
	if schedInterval <= 0 {
		schedInterval = time.Hour
	}
	opts := core.EngineOptions{
		Config:            cfg,
		ConfigPath:        filepath.Join(dataDir, "config.json"),
		SchedulerInterval: schedInterval,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	}
	if clk != nil {
		opts.Now = clk.Now
	}
	if acpFactory != nil {
		opts.NewACPClient = acpFactory.New
	}
	eng, err := core.NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	return eng
}

func p216Owner() model.CallerIdentity {
	return model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-desktop"}
}

func p216CreateTask(t *testing.T, eng *core.Engine, req model.TaskCreateRequest) model.ManagedTask {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal task.create: %v", err)
	}
	resp, execErr := eng.ExecuteAction(context.Background(), p216Owner(), model.ActionInvokeRequest{
		Action:    model.ActionTaskCreate,
		Workspace: req.WorkspaceID,
		Params:    raw,
	})
	if execErr != nil {
		t.Fatalf("task.create %q: %v", req.Title, execErr)
	}
	task, ok := resp.Data.(model.ManagedTask)
	if !ok {
		t.Fatalf("unexpected task.create data: %#v", resp.Data)
	}
	return task
}

func p216ForkTaskSegment(t *testing.T, eng *core.Engine, wsID, branchRef, taskID, worktreeDir string, harness model.HarnessKind, mdl string) model.SegmentForkResponse {
	t.Helper()
	raw, _ := json.Marshal(model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       branchRef,
		Role:            model.SegmentRoleTask,
		Brief:           "execute task " + taskID,
		WorkspaceID:     wsID,
		WorkspaceDir:    worktreeDir,
		TaskID:          taskID,
		Harness:         harness,
		Model:           mdl,
	})
	resp, execErr := eng.ExecuteAction(context.Background(), p216Owner(), model.ActionInvokeRequest{
		Action:    model.ActionSegmentFork,
		Workspace: wsID,
		Params:    raw,
	})
	if execErr != nil {
		t.Fatalf("segment.fork %s: %v", branchRef, execErr)
	}
	forkResp, ok := resp.Data.(model.SegmentForkResponse)
	if !ok {
		t.Fatalf("unexpected segment.fork data: %#v", resp.Data)
	}
	return forkResp
}

func p216WaitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// V2-13: Internal fork task (with cross-harness takeover keeping one stable card)
// + External A/42 and B/42. Close Kanban, reopen Kanban, cancel B/42 (never A/42),
// verify offline/uncertain preservation, simulate completion racing ahead of cancel,
// and verify stale receipts cannot overwrite newer state and view == chat conclusion.
func TestP216_V213_InternalAndExternalA42B42CloseReopenCancelAndCompletionRace(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		yes := true
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessCodex): {
				HarnessID:              string(model.HarnessCodex),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				LoginEnvFingerprint:    "login-codex-b",
				Models: map[string]model.ModelPermissionRule{
					"codex-backup": {ModelID: "codex-backup", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				LoginEnvFingerprint:    "login-claude-a",
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() { _ = eng.Close() }()

	// Allow autonomous takeover onto backup harness/model for internal task stability verification.
	eng.SetDotTakeoverJudge(p216MockJudge{})

	wsA, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-v213",
		RootPath:    filepath.Join(dataDir, "repo-v213"),
		Name:        "V2-13 Repo",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}

	// 1. Seed 1 internal fork task + 2 external workflow tasks A/42 and B/42 (colliding remote ID 42).
	wt1 := filepath.Join(dataDir, "wt-att-1")
	wt2 := filepath.Join(dataDir, "wt-att-2")
	internalTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:                 "task-int-1",
		Kind:               model.TaskKindInternalFork,
		WorkspaceID:        wsA.ID,
		BranchRef:          "task/int-1",
		Title:              "重构登录表单校验",
		AnchorMasterMsgID:  "m-anchor-1",
		AcceptanceCriteria: []string{"保留全部单测", "无回归"},
		Harness:            model.HarnessClaude,
		Model:              "claude-sonnet",
	})
	fork1 := p216ForkTaskSegment(t, eng, wsA.ID, "task/int-1", internalTask.ID, wt1, model.HarnessClaude, "claude-sonnet")
	internalTask, att1, attErr := eng.StartTaskAttempt(p216Owner(), internalTask.ID, model.TaskAttempt{
		SegmentID:           fork1.Segment.SegmentID,
		BranchRef:           fork1.Branch.Ref,
		Harness:             model.HarnessClaude,
		Model:               "claude-sonnet",
		WorktreePath:        wt1,
		LoginEnvFingerprint: "login-claude-a",
	}, nil)
	if attErr != nil {
		t.Fatalf("StartTaskAttempt: %v", attErr)
	}

	taskA42 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-ext-a42",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: wsA.ID,
		Title:       "工具 A 审查 #42",
		ExternalRef: &model.ExternalTaskRef{
			Connection:     "A",
			Account:        "acct-a",
			RemoteID:       "42",
			RemoteObject:   "review/42",
			RequestRef:     "req-a-42",
			SupportsQuery:  true,
			SupportsCancel: true,
			RemoteStatus:   "running",
		},
	})
	taskB42 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-ext-b42",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: wsA.ID,
		Title:       "工具 B 审查 #42",
		ExternalRef: &model.ExternalTaskRef{
			Connection:     "B",
			Account:        "acct-b",
			RemoteID:       "42",
			RemoteObject:   "review/42",
			RequestRef:     "req-b-42",
			SupportsQuery:  true,
			SupportsCancel: true,
			RemoteStatus:   "running",
		},
	})

	extClient := &p216ExternalClient{}
	eng.SetExternalTaskClient(extClient)

	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     st.Sidebar(),
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Workspace:   wsA.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}

	// Open Kanban -> all 3 tasks projected cleanly, A/42 and B/42 strictly separated.
	open1, err := kb.Open(ctx, false)
	if err != nil {
		t.Fatalf("kb.Open: %v", err)
	}
	if cards := kb.Cards(); len(cards) != 3 {
		t.Fatalf("expected 3 cards (internal + A/42 + B/42), got %d", len(cards))
	}
	cardA, _ := kb.Card(taskA42.ID)
	cardB, _ := kb.Card(taskB42.ID)
	if cardA.ExternalDisplayRef != "A/42" || cardB.ExternalDisplayRef != "B/42" {
		t.Fatalf("expected distinct external display refs A/42 & B/42, got %q & %q", cardA.ExternalDisplayRef, cardB.ExternalDisplayRef)
	}

	// Trigger cross-harness takeover on internal task -> still ONE single card keyed by TaskID!
	permOK, loginOK := true, true
	takeoverResp, err := kb.RequestCrossHarnessTakeover(ctx, internalTask.ID, model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: model.HarnessCodex, Model: "codex-backup"}},
		WorktreePath:    wt2,
		EnvCheck: &model.TakeoverEnvSnapshot{
			ActualWorktreePath:  wt2,
			PermissionsOK:       &permOK,
			LoginAvailable:      &loginOK,
			LoginEnvFingerprint: "login-codex-b",
		},
		Reason: "claude quota exhausted",
	})
	if err != nil || !takeoverResp.TakenOver {
		t.Fatalf("RequestCrossHarnessTakeover failed: err=%v resp=%+v", err, takeoverResp)
	}
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore after takeover: %v", err)
	}
	if cards := kb.Cards(); len(cards) != 3 {
		t.Fatalf("cross-harness takeover must NOT duplicate card; expected 3 cards, got %d", len(cards))
	}
	cardInt, _ := kb.Card(internalTask.ID)
	if cardInt.TaskID != internalTask.ID || cardInt.AttemptCount != 2 || cardInt.Harness != model.HarnessCodex || cardInt.Model != "codex-backup" {
		t.Fatalf("expected single card updated to attempt #2 codex/codex-backup, got %+v", cardInt)
	}

	// Stale callback from sealed attempt #1 MUST be rejected by Core and visible as read-only audit only.
	staleCB, cbErr := eng.ProcessTaskAttemptCallback(internalTask.ID, att1.ID, fork1.Segment.SegmentID, att1.Epoch, core.AttemptCallback{
		CallbackID:   "late-att1-cb",
		Kind:         "completion",
		Status:       "completed",
		ProgressNote: "stale old attempt completion",
	})
	if cbErr != nil || staleCB.Accepted || !staleCB.Stale {
		t.Fatalf("expected stale attempt callback rejected, got res=%+v err=%v", staleCB, cbErr)
	}

	// 2. Select B/42, close Kanban, reopen Kanban -> zero tasks lost, old selection expired, fresh ViewID.
	oldSel, err := kb.SelectCard(taskB42.ID)
	if err != nil {
		t.Fatalf("SelectCard B/42: %v", err)
	}
	if !kb.Close() {
		t.Fatal("expected kb.Close() true")
	}
	if err := st.Sidebar().ResolveSelection(*oldSel); !errors.Is(err, ErrSelectionExpired) {
		t.Fatalf("expected old selection expired after close, got %v", err)
	}

	open2, err := kb.Open(ctx, false)
	if err != nil {
		t.Fatalf("kb.Open reopen: %v", err)
	}
	if open2.ViewID == open1.ViewID {
		t.Fatalf("reopened Kanban must allocate fresh ViewID, still got %s", open2.ViewID)
	}
	if kb.SelectedTaskID() != "" {
		t.Fatalf("reopened Kanban must start with empty selection, got %q", kb.SelectedTaskID())
	}
	if len(kb.Cards()) != 3 {
		t.Fatalf("closing/reopening Kanban must lose zero tasks; got %d", len(kb.Cards()))
	}

	// 3. Cancel B/42 while B is offline -> preserves last confirmed state & needs_verification; NEVER routes to A/42!
	extClient.onCancel = func(_ context.Context, ref model.ExternalTaskRef) (core.ExternalCancelResult, error) {
		return core.ExternalCancelResult{Offline: true, Evidence: "connection B unreachable"}, nil
	}
	clk.Advance(2 * time.Minute)
	outBOffline, err := kb.CancelTaskFromKanban(ctx, taskB42.ID, nil, "cancel B while offline")
	if err != nil {
		t.Fatalf("CancelTaskFromKanban B offline: %v", err)
	}
	if outBOffline.FinalStatus != "needs_verification" || outBOffline.Card.DisplayPhase != KanbanPhaseNeedsVerification {
		t.Fatalf("expected B/42 needs_verification when offline, got %+v", outBOffline)
	}
	if outBOffline.Card.ExternalRef == nil || !outBOffline.Card.ExternalRef.Offline || outBOffline.Card.ExternalRef.LastCheckedAt.IsZero() {
		t.Fatalf("expected offline flag and LastCheckedAt preserved on B/42: %+v", outBOffline.Card.ExternalRef)
	}
	for _, call := range extClient.CancelCalls() {
		if call.Connection != "B" || call.RemoteID != "42" {
			t.Fatalf("cancel misrouted to wrong external ref: %+v", call)
		}
	}
	// A/42 must be completely untouched!
	cardAAfterB, _ := kb.Card(taskA42.ID)
	if cardAAfterB.Status != "in_progress" || cardAAfterB.Cancelling {
		t.Fatalf("A/42 must remain untouched when canceling B/42, got %+v", cardAAfterB)
	}

	// 4. Simulate completion racing ahead of cancel on B/42!
	// Inside CancelExternalTask, deliver remote completion first, then return AlreadyCompleted.
	extClient.onCancel = func(_ context.Context, ref model.ExternalTaskRef) (core.ExternalCancelResult, error) {
		if _, evErr := eng.ReceiveExternalTaskEvent(ref.Connection, ref.RemoteID, core.ExternalTaskEvent{
			EventID:   "evt-b42-done",
			RemoteSeq: 10,
			Status:    "completed",
			Summary:   "B/42 review approved before cancel arrived",
			Evidence:  "remote_rev=10",
		}); evErr != nil {
			return core.ExternalCancelResult{}, fmt.Errorf("ReceiveExternalTaskEvent failed: %w", evErr)
		}
		return core.ExternalCancelResult{
			AlreadyCompleted: true,
			RemoteStatus:     "completed",
			RemoteSeq:        10,
			Evidence:         "remote_rev=10",
		}, nil
	}
	outBRace, err := kb.CancelTaskFromKanban(ctx, taskB42.ID, nil, "retry cancel B")
	if err != nil {
		t.Fatalf("CancelTaskFromKanban B race: %v", err)
	}
	if outBRace.FinalStatus != "completed" || outBRace.Card.DisplayPhase != KanbanPhaseCompleted {
		t.Fatalf("verified completion racing ahead must win over cancel, got %+v", outBRace)
	}

	// 5. Out-of-order / stale external event (seq 5 < 10) and stale Kanban event cannot overwrite completed state!
	staleExtRes, extErr := eng.ReceiveExternalTaskEvent("B", "42", core.ExternalTaskEvent{
		EventID:   "evt-b42-old",
		RemoteSeq: 5,
		Status:    "in_progress",
		Summary:   "stale progress",
	})
	if extErr != nil || staleExtRes.Accepted || !staleExtRes.Stale {
		t.Fatalf("expected stale external event rejected, got res=%+v err=%v", staleExtRes, extErr)
	}
	staleUIApplied, staleReason := kb.ApplyEvent(model.Event{
		Kind: model.EventTaskChanged,
		Task: &model.ManagedTask{
			ID:      taskB42.ID,
			Title:   taskB42.Title,
			Status:  "in_progress",
			Version: 1, // strictly older than current version
		},
	})
	if staleUIApplied || staleReason == "" {
		t.Fatalf("expected stale task event rejected by KanbanApp, got applied=%v reason=%q", staleUIApplied, staleReason)
	}

	// 6. Verify Kanban card conclusion matches Core/chat authoritative task.get 100%, with 0 model calls!
	coreTaskResp, execErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action:   model.ActionTaskGet,
		TargetID: taskB42.ID,
	})
	if execErr != nil {
		t.Fatalf("task.get B/42: %v", execErr)
	}
	coreB := coreTaskResp.Data.(model.ManagedTask)
	finalB, _ := kb.Card(taskB42.ID)
	if finalB.Status != coreB.Status || finalB.Version != coreB.Version || finalB.Status != "completed" {
		t.Fatalf("Kanban view (%s v%d) disagrees with Core/chat (%s v%d)", finalB.Status, finalB.Version, coreB.Status, coreB.Version)
	}
	if acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model prompts/wakes in V2-13, got prompts=%d", acp.prompts.Load())
	}
}

// V2-14: Settings and Kanban share the side container, pinning, switching,
// narrow-screen return preserving drafts/scroll/focus, closing invalidating old
// selection, reopening with fresh ViewID, plus degraded fallback & anti-spoofing.
func TestP216_V214_SettingsAndKanbanSharedSidebarPinSwitchNarrowReturnCloseReopen(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	acp.disableAll.Store(true)
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour)
	defer func() { _ = eng.Close() }()

	t1 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v214-1",
		Title: "核对看板侧边容器切换",
	})
	t2 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v214-2",
		Title: "验证关闭重开失效旧选区",
	})

	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	sb := st.Sidebar()

	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb,
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}

	// Anti-spoofing: external page cannot claim KanbanAppID or dorothy-app://kanban-tasks!
	if _, spoofErr := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  KanbanAppID,
		Title:  "假看板",
		Trust:  AppTrustExternal,
		Origin: "https://evil.invalid",
	}, ViewSnapshotProjection{}, false); !errors.Is(spoofErr, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim when external app spoofs KanbanAppID, got %v", spoofErr)
	}
	if _, spoofErr := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  "fake-kanban",
		Title:  "假看板",
		Trust:  AppTrustExternal,
		Origin: KanbanAppOrigin,
	}, ViewSnapshotProjection{}, false); !errors.Is(spoofErr, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim when external app spoofs dorothy-app://kanban-tasks, got %v", spoofErr)
	}

	// 1. Open Settings and Kanban in the shared side container, pin both.
	sb.RegisterBuiltinSampleApps()
	settingsSnap, err := st.OpenSideApp(SampleAppSettingsID)
	if err != nil {
		t.Fatalf("OpenSideApp settings: %v", err)
	}
	kanbanSnap1, err := kb.Open(ctx, false)
	if err != nil {
		t.Fatalf("kb.Open: %v", err)
	}
	if err := sb.PinApp(SampleAppSettingsID); err != nil {
		t.Fatalf("PinApp settings: %v", err)
	}
	if err := sb.PinApp(KanbanAppID); err != nil {
		t.Fatalf("PinApp kanban: %v", err)
	}

	// Record distinct per-App objects, drafts, scroll positions, and Kanban selection.
	_ = sb.SetPanelObject(SampleAppSettingsID, "settings:harness")
	_ = sb.SetPanelDraft(SampleAppSettingsID, "设置草稿：字体 15px")
	_ = sb.SetPanelScroll(SampleAppSettingsID, 120)

	if err := kb.RecordLocalEdit("筛选：进行中"); err != nil {
		t.Fatalf("RecordLocalEdit: %v", err)
	}
	_ = sb.SetPanelScroll(KanbanAppID, 280)
	kanbanSel, err := kb.SelectCard(t2.ID)
	if err != nil {
		t.Fatalf("SelectCard t2: %v", err)
	}

	// 2. Switch Kanban -> Settings -> Kanban: both preserve their exact objects, drafts, and scroll!
	if _, err := st.OpenSideApp(SampleAppSettingsID); err != nil {
		t.Fatalf("switch to settings: %v", err)
	}
	snapOnSettings := sb.Snapshot()
	if snapOnSettings.ActivePanel == nil || snapOnSettings.ActivePanel.AppID != SampleAppSettingsID ||
		snapOnSettings.ActivePanel.ActiveObjectID != "settings:harness" ||
		snapOnSettings.ActivePanel.LocalDraft != "设置草稿：字体 15px" ||
		snapOnSettings.ActivePanel.ScrollY != 120 ||
		snapOnSettings.ActivePanel.ViewID != settingsSnap.ViewID {
		t.Fatalf("settings state not preserved on switch: %+v", snapOnSettings.ActivePanel)
	}

	if _, err := st.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("switch back to kanban: %v", err)
	}
	snapOnKanban := sb.Snapshot()
	if snapOnKanban.ActivePanel == nil || snapOnKanban.ActivePanel.AppID != KanbanAppID ||
		snapOnKanban.ActivePanel.ActiveObjectID != t2.ID ||
		snapOnKanban.ActivePanel.LocalDraft != "筛选：进行中" ||
		snapOnKanban.ActivePanel.ScrollY != 280 ||
		snapOnKanban.ActivePanel.ViewID != kanbanSnap1.ViewID {
		t.Fatalf("kanban state not preserved on switch: %+v", snapOnKanban.ActivePanel)
	}

	// 3. Narrow-screen round-trip: BackToChatFromSide preserves chat draft & focus, ShowSidePane returns to Kanban.
	sb.SetWideLayoutMode(false)
	st.SetChatDraft("窄屏未发送草稿")
	st.BackToChatFromSide()
	if sb.Snapshot().NarrowShowingSide {
		t.Fatal("expected NarrowShowingSide=false after BackToChatFromSide")
	}
	if st.ChatDraft() != "窄屏未发送草稿" {
		t.Fatalf("chat draft lost on narrow return: %q", st.ChatDraft())
	}
	if !sb.ShowSidePane() || !sb.Snapshot().NarrowShowingSide {
		t.Fatal("expected ShowSidePane to reveal Kanban again")
	}

	// 4. Close Kanban -> old selection expires, pin stays dormant, reopening allocates fresh ViewID with no old selection!
	oldBinding, _ := sb.BindingFor(KanbanAppID)
	if !kb.Close() {
		t.Fatal("expected kb.Close() true")
	}
	if !sb.IsPinned(KanbanAppID) {
		t.Fatal("closing Kanban must keep pin shortcut intact")
	}
	if err := sb.ResolveSelection(*kanbanSel); !errors.Is(err, ErrSelectionExpired) {
		t.Fatalf("old selection must expire after close, got %v", err)
	}
	// Old channel token must be rejected after close.
	if _, cmdErr := kb.HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       oldBinding.ViewID,
		NavEpoch:     oldBinding.NavEpoch,
		Origin:       oldBinding.Origin,
		ChannelToken: oldBinding.ChannelToken,
		Action:       "cancel",
		TaskID:       t1.ID,
	}); !errors.Is(cmdErr, ErrViewChannelRevoked) {
		t.Fatalf("expected ErrViewChannelRevoked for stale closed channel token, got %v", cmdErr)
	}

	kanbanSnap2, err := kb.Open(ctx, false)
	if err != nil {
		t.Fatalf("kb.Open after close: %v", err)
	}
	if kanbanSnap2.ViewID == kanbanSnap1.ViewID {
		t.Fatalf("expected fresh ViewID on reopen, got same %s", kanbanSnap2.ViewID)
	}
	if kb.SelectedTaskID() != "" || sb.Snapshot().ActiveSelection != nil {
		t.Fatalf("reopened Kanban must not inherit old selection: selected=%q activeSel=%+v", kb.SelectedTaskID(), sb.Snapshot().ActiveSelection)
	}
	if len(kb.Cards()) != 2 {
		t.Fatalf("expected 2 live tasks preserved after reopen, got %d", len(kb.Cards()))
	}

	// 5. Pinning never starts background work or wakes model: test dormant pin restore on fresh SidebarManager!
	pinned := sb.PinnedApps()
	freshSB := NewSidebarManager(NewFakeWebViewBackend())
	freshSB.RestorePinnedApps(pinned)
	freshMetrics := freshSB.Metrics()
	if freshMetrics.MountedCount != 0 || freshMetrics.OpenCount != 0 || freshMetrics.WakeCount != 0 {
		t.Fatalf("restored pinned apps must remain dormant with 0 mounted/wakes: %+v", freshMetrics)
	}
	if sb.Metrics().WakeCount != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("sidebar pin/switch/close/reopen must trigger 0 model wakes: sbWake=%d prompts=%d", sb.Metrics().WakeCount, acp.prompts.Load())
	}

	// 6. Degraded fallback when WebView backend is unavailable: Core & Kanban task projection stay usable.
	degradedSB := NewSidebarManager(UnavailableWebViewBackend{Reason: "no WebView2 in test"})
	degradedKB, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     degradedSB,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp degraded: %v", err)
	}
	degSnap, err := degradedKB.Open(ctx, false)
	if err != nil {
		t.Fatalf("degradedKB.Open: %v", err)
	}
	if degSnap.Status != ViewStatusDegraded || len(degradedKB.Cards()) != 2 {
		t.Fatalf("expected ViewStatusDegraded with 2 live Core task cards, got status=%s cards=%d", degSnap.Status, len(degradedKB.Cards()))
	}
	if summary := KanbanCardSummary(degradedKB.Cards()[0]); !strings.Contains(summary, t1.ID) {
		t.Fatalf("expected readable degraded summary containing task ID %s, got %q", t1.ID, summary)
	}
}

// V2-16: Continuous typing, saving doc, revising agreement, and canceling a task
// while a model turn is actively blocked in flight.
// Proves:
//   - typing & doc save refresh only local/view state (0 model wakes)
//   - agreement revision marks next-turn rotation (0 immediate model wakes)
//   - task cancel immediately takes Core's direct control path WITHOUT waiting on the blocked model turn!
func TestP216_V216_EventClassificationAndImmediateCancelBypassingBlockedModel(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{
		promptStart: make(chan struct{}, 4),
		promptGate:  make(chan struct{}),
	}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour)
	defer func() {
		close(acp.promptGate)
		_ = eng.Close()
	}()

	// Seed a task to cancel while the model turn is blocked.
	task := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v216-cancel",
		Title: "可立即取消的后台任务",
	})

	// Launch a slow/blocked master chat turn so the main model queue is occupied!
	if err := eng.Send(model.Command{
		Kind: model.CmdSendMessage,
		Text: "请详细分析这份长文档（模拟慢轮次）",
	}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}
	select {
	case <-acp.promptStart:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocked model turn to start")
	}
	// Find the master message ID persisted in history so we can back an agreement revision.
	histResp, histErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action: model.ActionHistoryRecent,
		Params: json.RawMessage(`{"limit":10}`),
	})
	if histErr != nil {
		t.Fatalf("history.recent: %v", histErr)
	}
	msgs := histResp.Data.([]model.HistoryMessage)
	masterMsgID := ""
	for _, m := range msgs {
		if m.Speaker == model.SpeakerMaster {
			masterMsgID = m.ID
			break
		}
	}
	if masterMsgID == "" {
		t.Fatalf("expected persisted master message in history, got %+v", msgs)
	}

	wakesBefore := acp.prompts.Load() // 1 (the single blocked chat turn)

	st := NewState(eng)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     st.Sidebar(),
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("kb.Open: %v", err)
	}

	// 1. Continuous typing (10 keystrokes) -> local draft only, 0 wakes.
	for i := 1; i <= 10; i++ {
		if err := kb.RecordLocalEdit(fmt.Sprintf("连续输入第 %d 次", i)); err != nil {
			t.Fatalf("RecordLocalEdit %d: %v", i, err)
		}
	}

	// 2. Saving doc / view refresh -> refreshes view & state only, 0 wakes.
	if _, err := kb.RecordDocSave(ctx, false); err != nil {
		t.Fatalf("RecordDocSave: %v", err)
	}

	// 3. Revising standing agreement -> persisted in Core & marked NeedsRotation for NEXT turn, 0 immediate wakes.
	ag, err := kb.SubmitAgreementRevision(ctx, masterMsgID, "汇报结果一律保持简明要点")
	if err != nil {
		t.Fatalf("SubmitAgreementRevision: %v", err)
	}
	if !ag.Active {
		t.Fatalf("expected active agreement, got %+v", ag)
	}
	cfgResp, cfgErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{Action: model.ActionConfigGet})
	if cfgErr != nil {
		t.Fatalf("config.get: %v", cfgErr)
	}
	cfgView := cfgResp.Data.(model.ConfigView)
	if !cfgView.NeedsRotation {
		t.Fatal("expected agreement revision to mark NeedsRotation so it takes effect on next turn")
	}

	// 4. Cancel task WHILE the model turn is STILL blocked on acp.promptGate!
	cancelDone := make(chan KanbanCancelOutcome, 1)
	cancelErrCh := make(chan error, 1)
	go func() {
		out, cErr := kb.CancelTaskFromKanban(ctx, task.ID, nil, "immediate owner cancel")
		if cErr != nil {
			cancelErrCh <- cErr
			return
		}
		cancelDone <- out
	}()

	select {
	case cErr := <-cancelErrCh:
		t.Fatalf("CancelTaskFromKanban failed: %v", cErr)
	case out := <-cancelDone:
		if !out.BypassedModelTurn || out.WokeModel || out.FinalStatus != "cancelled" {
			t.Fatalf("expected immediate direct-control cancel without waking model, got %+v", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel blocked waiting for model turn — violated V2-16 immediate control path!")
	}

	// Record actual model wake count: MUST still equal wakesBefore (0 additional wakes)!
	wakesAfter := acp.prompts.Load()
	if wakesAfter != wakesBefore {
		t.Fatalf("expected 0 extra model wakes across typing/save/agreement/cancel, before=%d after=%d", wakesBefore, wakesAfter)
	}
	m := kb.Metrics()
	if m.LocalEditCount != 10 || m.DocSaveCount != 1 || m.AgreementRevCount != 1 || m.ImmediateControlCount != 1 || m.ActualModelWakeCount != 0 {
		t.Fatalf("unexpected V2-16 event-class metrics: %+v", m)
	}
}

// V2-20: Master cancels Task 1 from Kanban (entering cancelling while awaiting
// confirmation — NEVER prematurely showing cancelled), switches selection to Task 2,
// cancels Task 2 from chat via frozen ref using the exact same ActionTaskCancel
// validation path, then lets Task 1's confirmation and a late stale receipt arrive.
func TestP216_V220_BidirectionalCancelSharedValidationSelectionSwitchAndLateReceipt(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	acp.disableAll.Store(true)
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour)
	defer func() { _ = eng.Close() }()

	task1 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v220-1",
		Kind:  model.TaskKindExternalWorkflow,
		Title: "看板发起取消的任务 1",
		ExternalRef: &model.ExternalTaskRef{
			Connection:     "Ext1",
			RemoteID:       "101",
			SupportsCancel: true,
			RemoteStatus:   "running",
		},
	})
	task2 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v220-2",
		Kind:  model.TaskKindExternalWorkflow,
		Title: "对话发起取消的任务 2",
		ExternalRef: &model.ExternalTaskRef{
			Connection:     "Ext2",
			RemoteID:       "202",
			SupportsCancel: true,
			RemoteStatus:   "running",
		},
	})
	task3 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-v220-3",
		Title: "后续切过去选中的任务 3",
	})

	// Gate task1's remote cancel so we can observe the intermediate "cancelling" state!
	t1CancelStarted := make(chan struct{}, 1)
	t1CancelRelease := make(chan struct{})
	extClient := &p216ExternalClient{
		onCancel: func(_ context.Context, ref model.ExternalTaskRef) (core.ExternalCancelResult, error) {
			if ref.Connection == "Ext1" {
				t1CancelStarted <- struct{}{}
				<-t1CancelRelease
				return core.ExternalCancelResult{
					ConfirmedCancelled: true,
					RemoteStatus:       "cancelled",
					RemoteSeq:          2,
					Evidence:           "ext1_confirmed_cancelled",
				}, nil
			}
			return core.ExternalCancelResult{
				ConfirmedCancelled: true,
				RemoteStatus:       "cancelled",
				RemoteSeq:          2,
				Evidence:           "ext2_confirmed_cancelled",
			}, nil
		},
	}
	eng.SetExternalTaskClient(extClient)

	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     st.Sidebar(),
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("kb.Open: %v", err)
	}

	// 1. Master selects Task 1 and initiates cancel from Kanban (async, awaiting remote confirm).
	if _, err := kb.SelectCard(task1.ID); err != nil {
		t.Fatalf("SelectCard task1: %v", err)
	}
	type cancelRes struct {
		out KanbanCancelOutcome
		err error
	}
	t1ResCh := make(chan cancelRes, 1)
	go func() {
		v := task1.Version
		out, cErr := kb.CancelTaskFromKanban(ctx, task1.ID, &v, "cancel from kanban")
		t1ResCh <- cancelRes{out: out, err: cErr}
	}()

	select {
	case <-t1CancelStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task1 cancel to reach external client")
	}

	// CRITICAL V2-20 check: while awaiting confirmation, Task 1 MUST show "cancelling" ("正在请求取消"),
	// NEVER prematurely "cancelled"! And the live WebView DOM must match!
	c1Mid, _ := kb.Card(task1.ID)
	if c1Mid.DisplayPhase != KanbanPhaseCancelling || !c1Mid.ConfirmPending || c1Mid.StatusLabelZH != "正在请求取消" {
		t.Fatalf("Task 1 must display cancelling (ConfirmPending=true) while awaiting confirmation, got %+v", c1Mid)
	}
	if c1Mid.Status == "cancelled" || c1Mid.DisplayPhase == KanbanPhaseCancelled {
		t.Fatalf("Task 1 prematurely showed cancelled before confirmation: %+v", c1Mid)
	}
	wvInsts := fakeWV.Instances()
	if len(wvInsts) == 0 || !strings.Contains(wvInsts[len(wvInsts)-1].HTML(), `data-phase="cancelling"`) {
		t.Fatalf("expected live WebView DOM to reflect data-phase=\"cancelling\" while awaiting confirmation")
	}

	// 2. Master switches Kanban selection to Task 2, freezes ref at send-time, switches selection
	// again to Task 3, then cancels Task 2 from chat!
	if _, err := kb.SelectCard(task2.ID); err != nil {
		t.Fatalf("SelectCard task2: %v", err)
	}
	frozenT2, err := kb.FreezeSelectedTaskRef("chat-cancel-t2")
	if err != nil {
		t.Fatalf("FreezeSelectedTaskRef task2: %v", err)
	}
	// Switch selection to Task 3 BEFORE chat executes cancel!
	if _, err := kb.SelectCard(task3.ID); err != nil {
		t.Fatalf("SelectCard task3: %v", err)
	}

	outT2, err := kb.CancelTaskFromChat(ctx, frozenT2, "cancel task2 from chat")
	if err != nil {
		t.Fatalf("CancelTaskFromChat task2: %v", err)
	}
	if outT2.Source != "chat" || outT2.SharedAction != model.ActionTaskCancel || outT2.TaskID != task2.ID || outT2.FinalStatus != "cancelled" {
		t.Fatalf("expected chat cancel to cancel Task 2 via shared ActionTaskCancel, got %+v", outT2)
	}

	// Verify Task 3 (currently selected) was NEVER touched by either Task 1 or Task 2 cancel!
	c3AfterT2, _ := kb.Card(task3.ID)
	if c3AfterT2.Status != "in_progress" || c3AfterT2.Cancelling {
		t.Fatalf("Task 3 must remain untouched when canceling Task 2 from chat, got %+v", c3AfterT2)
	}

	// 3. Release Task 1 confirmation while Task 3 is STILL selected -> updates ONLY Task 1!
	close(t1CancelRelease)
	res1 := <-t1ResCh
	if res1.err != nil {
		t.Fatalf("Task 1 cancel failed: %v", res1.err)
	}
	if !res1.out.ObservedCancellingBeforeConfirm || res1.out.Source != "kanban" || res1.out.SharedAction != model.ActionTaskCancel || res1.out.FinalStatus != "cancelled" {
		t.Fatalf("unexpected Task 1 cancel outcome: %+v", res1.out)
	}
	if kb.SelectedTaskID() != task3.ID {
		t.Fatalf("selection should remain on Task 3, got %q", kb.SelectedTaskID())
	}
	c3AfterT1, _ := kb.Card(task3.ID)
	if c3AfterT1.Status != "in_progress" || c3AfterT1.Cancelling {
		t.Fatalf("Task 1 completion receipt must NOT mutate currently selected Task 3, got %+v", c3AfterT1)
	}

	// 4. Stale expected_version rejected identically via shared validation path (both Kanban & chat).
	staleVer := 1
	staleOut, staleErr := kb.CancelTaskFromKanban(ctx, task1.ID, &staleVer, "stale retry")
	if staleErr == nil || !staleOut.Conflict || staleOut.ConflictCode != "version_conflict" {
		t.Fatalf("expected version_conflict on stale Kanban cancel, got out=%+v err=%v", staleOut, staleErr)
	}

	// 5. Late stale receipt for Task 1 (older version / trying to regress cancelled -> in_progress)
	// MUST be rejected without overwriting Task 1 or mutating selected Task 3!
	applied, rejectReason := kb.ApplyLateCancelReceipt(task1.ID, model.ManagedTask{
		ID:      task1.ID,
		Title:   task1.Title,
		Status:  "in_progress",
		Version: 1,
	})
	if applied || rejectReason == "" {
		t.Fatalf("expected late stale receipt rejected, got applied=%v reason=%q", applied, rejectReason)
	}
	c1Final, _ := kb.Card(task1.ID)
	c3Final, _ := kb.Card(task3.ID)
	if c1Final.Status != "cancelled" || len(c1Final.LocalStaleReceipts) == 0 {
		t.Fatalf("Task 1 must stay cancelled with recorded stale receipt audit, got %+v", c1Final)
	}
	if c3Final.Status != "in_progress" {
		t.Fatalf("Task 3 must remain in_progress after late receipt for Task 1, got %+v", c3Final)
	}
}

// V2-23: First ask about the selected Kanban task (lightweight reference only,
// zero full transcript/body dump, zero unrelated docs, zero AppContext/screenshot,
// temporary ref released after query), then ask Dorothy to shorten a writing
// selection (universal observation only, zero business AppContext).
func TestP216_V223_LightweightKanbanRefQueryAndUniversalSelectionNoUnrelatedDump(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour)
	defer func() { _ = eng.Close() }()

	// Seed a Kanban task with a backing segment containing a long secret/transcript,
	// PLUS an unrelated task so we verify neither leaks into the lightweight ref query.
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-v223",
		RootPath:    filepath.Join(dataDir, "repo-v223"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	selTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-v223-sel",
		WorkspaceID: ws.ID,
		BranchRef:   "task/v223-sel",
		Title:       "核查发布日志",
	})
	forkResp := p216ForkTaskSegment(t, eng, ws.ID, "task/v223-sel", selTask.ID, filepath.Join(dataDir, "wt-v223"), model.HarnessClaude, "claude-sonnet")
	if _, mErr := eng.SendSegmentMessage(ctx, p216Owner(), model.SegmentMessageRequest{
		SegmentID: forkResp.Segment.SegmentID,
		Speaker:   model.SpeakerMaster,
		Text:      "SENSITIVE_FULL_TRANSCRIPT_BODY_SHOULD_NOT_BE_DUMPED_IN_REF_QUERY",
	}); mErr != nil {
		t.Fatalf("SendSegmentMessage: %v", mErr)
	}
	_ = p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-v223-other",
		WorkspaceID: ws.ID,
		Title:       "UNRELATED_TASK_PAYLOAD_MUST_NOT_ENTER_MODEL",
	})

	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	sb := st.Sidebar()
	tsHost := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar: sb,
		State:   st,
		Now:     clk.Now,
	})
	ctxCoord := NewAppContextCoordinator(AppContextCoordinatorOptions{
		Sidebar:  sb,
		TSBridge: tsHost,
		Now:      clk.Now,
	})

	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb,
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: p216Owner(),
		Workspace:   ws.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("kb.Open: %v", err)
	}
	if _, err := kb.SelectCard(selTask.ID); err != nil {
		t.Fatalf("SelectCard: %v", err)
	}

	// Open an unrelated writing external view with unrelated document body.
	writerPanel, err := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  "writer-v223",
		Title:  "写作编辑器",
		Trust:  AppTrustExternal,
		Origin: "https://writer.sample.invalid",
		AllowedActions: map[ViewAction]bool{
			ViewActionSelectObject: true,
			ViewActionAttachDraft:  true,
		},
		GrantedObjects: map[string]bool{"doc:blog-1": true},
	}, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenExternalApp writer: %v", err)
	}
	// Configure fake DOM eval on writer view for universal selection read (NO AppContext provider registered!).
	var writerInst *FakeWebViewInstance
	for _, inst := range fakeWV.Instances() {
		if inst.opts.AppID == "writer-v223" {
			writerInst = inst
		}
	}
	if writerInst == nil {
		t.Fatal("expected mounted FakeWebViewInstance for writer-v223")
	}
	writerInst.SetEvalHandler(func(script string) (any, error) {
		return map[string]any{
			"origin":           "https://writer.sample.invalid",
			"control_kind":     "textarea",
			"selection_kind":   "range",
			"node_id":          "para-2",
			"node_fingerprint": "fp-para-2",
			"selected_text":    "这一段描述过于冗长且包含多个重复修饰语，需要精简成一句话。",
			"before_context":   "前文：",
			"after_context":    "后文。",
			"start_offset":     0,
			"end_offset":       28,
		}, nil
	})

	// Register a real AppContext provider on writer-v223 to PROVE that universal selection
	// queries do NOT invoke business AppContext even when a provider is configured and enabled!
	writerBinding, ok := sb.BindingFor("writer-v223")
	if !ok {
		t.Fatal("missing binding for writer-v223")
	}
	if err := tsHost.ConfigureViewGrant(TSBridgeGrant{
		ViewID:  writerBinding.ViewID,
		Origin:  writerBinding.Origin,
		Enabled: true,
		AllowedMethods: map[BridgeMethod]bool{
			BridgeMethodContextProvide: true,
			BridgeMethodChatAttach:     true,
		},
		AllowedObjects: map[string]bool{"doc:blog-1": true},
		Timeout:        200 * time.Millisecond,
	}); err != nil {
		t.Fatalf("ConfigureViewGrant writer-v223: %v", err)
	}
	var providerCalls atomic.Int32
	if _, err := tsHost.RegisterContextProvider(writerBinding.ViewID, writerBinding.NavEpoch, writerBinding.Origin, writerBinding.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
		providerCalls.Add(1)
		return ContextQueryResponse{
			Status:   "ok",
			Object:   "doc:blog-1",
			Revision: "1",
			Text:     "SHOULD_NOT_BE_CALLED_FOR_UNIVERSAL_SELECTION",
		}, nil
	}); err != nil {
		t.Fatalf("RegisterContextProvider writer-v223: %v", err)
	}

	// Switch back to Kanban so Kanban is the active view for Query 1.
	if _, err := st.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("switch back to kanban: %v", err)
	}

	// --- Query 1: Ask about the selected Kanban task ---
	frozenRef, err := kb.FreezeSelectedTaskRef("req-v223-kanban-q1")
	if err != nil {
		t.Fatalf("FreezeSelectedTaskRef: %v", err)
	}
	qCtx, err := kb.ResolveQueryRef(frozenRef.RequestID)
	if err != nil {
		t.Fatalf("ResolveQueryRef: %v", err)
	}
	if qCtx.ObservationMode != "reference_only" || qCtx.FetchedFullBody || qCtx.AppContextInvoked || qCtx.ScreenshotTaken || qCtx.UnrelatedPayloadBytes != 0 {
		t.Fatalf("Query 1 must use lightweight reference_only with zero body/AppContext/screenshot/unrelated dump: %+v", qCtx)
	}
	if !strings.Contains(qCtx.Summary, selTask.ID) {
		t.Fatalf("Query 1 summary missing task ID %s: %q", selTask.ID, qCtx.Summary)
	}
	if strings.Contains(qCtx.Summary, "SENSITIVE_FULL_TRANSCRIPT_BODY") || strings.Contains(qCtx.Summary, "UNRELATED_TASK_PAYLOAD") {
		t.Fatalf("Query 1 leaked full transcript or unrelated payload: %q", qCtx.Summary)
	}
	if qCtx.Ref.AllowInMemoryOrDream() || qCtx.Ref.AllowInBackgroundDelegation() {
		t.Fatal("temporary Kanban ref must never be allowed in memory/dream/background delegation")
	}

	// Release temporary ref at end of Query 1 -> reusing it MUST fail with ErrKanbanRefReleased!
	if !kb.ReleaseQueryRef(frozenRef.RequestID) {
		t.Fatal("expected ReleaseQueryRef to return true")
	}
	if _, reuseErr := kb.ResolveQueryRef(frozenRef.RequestID); !errors.Is(reuseErr, ErrKanbanRefReleased) {
		t.Fatalf("expected ErrKanbanRefReleased after release, got %v", reuseErr)
	}

	// --- Query 2: Switch to writing view and ask Dorothy to shorten the selection ---
	if _, err := st.OpenSideApp("writer-v223"); err != nil {
		t.Fatalf("switch to writer: %v", err)
	}
	if _, err := sb.Observer().RecordLocalFocus("writer-v223", LocalFocusInput{
		ControlKind:     ControlTextarea,
		SelectionKind:   SelectionRange,
		NodeID:          "para-2",
		NodeFingerprint: "fp-para-2",
		RangeLabel:      "第 2 段选区",
		StartOffset:     0,
		EndOffset:       28,
		ObjectID:        "doc:blog-1",
	}); err != nil {
		t.Fatalf("RecordLocalFocus writer: %v", err)
	}
	if writerPanel == nil || writerPanel.ViewID == "" {
		t.Fatal("expected valid mounted writer panel")
	}
	frozenWriter, err := ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        "req-v223-writer-q2",
		MessageText:      "请帮我把这段选区缩写一下",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedUniversalSelection,
		AutoDetectDeixis: true,
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest writer: %v", err)
	}
	excerpt, err := ctxCoord.ReadFrozenSegment(ctx, frozenWriter.RequestID, ReadSegmentOptions{
		Caller:             ContextCallerMainTurn,
		NeedExcerpt:        true,
		AllowUniversalOnly: false,
	})
	if err != nil {
		t.Fatalf("ReadFrozenSegment writer: %v", err)
	}
	if excerpt.ModeUsed != "universal_observe" || !strings.Contains(excerpt.RawExcerpt, "过于冗长") {
		t.Fatalf("expected universal_observe excerpt for writing selection, got %+v", excerpt)
	}
	if strings.Contains(excerpt.RawExcerpt, "UNRELATED_TASK_PAYLOAD") || strings.Contains(excerpt.RawExcerpt, "SENSITIVE_FULL_TRANSCRIPT_BODY") {
		t.Fatalf("writing selection leaked unrelated Kanban/transcript data: %q", excerpt.RawExcerpt)
	}
	ctxCoord.ReleaseRequest(frozenWriter.RequestID)

	// Verify ZERO business AppContext calls (even with a live provider registered!) and ZERO screenshots across BOTH queries!
	if providerCalls.Load() != 0 {
		t.Fatalf("expected 0 business AppContext provider calls during V2-23 universal selection, got %d", providerCalls.Load())
	}
	ctxMetrics := ctxCoord.Metrics()
	kbMetrics := kb.Metrics()
	if ctxMetrics.ContextSummaryQueries != 0 || ctxMetrics.ContextSelectionQueries != 0 || ctxMetrics.ScreenshotsTaken != 0 {
		t.Fatalf("expected 0 business AppContext queries and 0 screenshots in V2-23, got %+v", ctxMetrics)
	}
	if kbMetrics.ReferenceOnlyQueries != 1 || kbMetrics.TempRefsReleased != 1 || kbMetrics.AppContextCalls != 0 || kbMetrics.ScreenshotsTaken != 0 {
		t.Fatalf("unexpected Kanban V2-23 metrics: %+v", kbMetrics)
	}
}

// V2-61: Two clients view the same background task segment (viewing never preempts),
// foreground sends soft steer and hard --interrupt steer (distinguished from task
// cancellation and never pulling segment to foreground), master takes over with
// version exclusivity (blocking parent/agent dispatch and stale version attempts),
// writes master message, disconnects/reconnects, then releases back to parent with
// bumped task version and synced requirements!
func TestP216_V261_DualViewSegmentSteerInterruptAndVersionedTakeoverRelease(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		yes := true
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() { _ = eng.Close() }()

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-v261",
		RootPath:    filepath.Join(dataDir, "repo-v261"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	// Fork a parent branch segment with a REAL Core-registered attempt credential,
	// then fork the background task segment from it so parent steer/message exclusion is verified end-to-end.
	parentFork, parentGrant, pfErr := eng.ForkSegmentWithGrant(ctx, p216Owner(), model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/v261-parent",
		Role:            model.SegmentRoleBranch,
		Brief:           "parent branch overseeing frontend refactor",
		WorkspaceID:     ws.ID,
		WorkspaceDir:    filepath.Join(dataDir, "wt-v261-parent"),
		Harness:         model.HarnessClaude,
		Model:           "claude-sonnet",
	})
	if pfErr != nil {
		t.Fatalf("ForkSegmentWithGrant parent: %v", pfErr)
	}
	task := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-v261-bg",
		WorkspaceID: ws.ID,
		BranchRef:   "task/v261-bg",
		Title:       "后台前端重构分支任务",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	forkRaw, _ := json.Marshal(model.SegmentForkRequest{
		ParentSegmentID: parentFork.Segment.SegmentID,
		BranchRef:       "task/v261-bg",
		Role:            model.SegmentRoleTask,
		Brief:           "execute task " + task.ID,
		WorkspaceID:     ws.ID,
		WorkspaceDir:    filepath.Join(dataDir, "wt-v261"),
		TaskID:          task.ID,
		Harness:         model.HarnessClaude,
		Model:           "claude-sonnet",
	})
	forkActResp, forkActErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action:    model.ActionSegmentFork,
		Workspace: ws.ID,
		Params:    forkRaw,
	})
	if forkActErr != nil {
		t.Fatalf("segment.fork task/v261-bg: %v", forkActErr)
	}
	fork := forkActResp.Data.(model.SegmentForkResponse)
	// Bind the task explicitly to the forked segment.
	updRaw, _ := json.Marshal(model.TaskUpdateRequest{ProgressNote: strPtrP216("initial background work")})
	_, _ = eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action:    model.ActionTaskUpdate,
		TargetID:  task.ID,
		Workspace: ws.ID,
		Params:    updRaw,
	})
	if _, _, sErr := eng.StartTaskAttempt(p216Owner(), task.ID, model.TaskAttempt{
		SegmentID:    fork.Segment.SegmentID,
		BranchRef:    fork.Branch.Ref,
		Harness:      model.HarnessClaude,
		Model:        "claude-sonnet",
		WorktreePath: filepath.Join(dataDir, "wt-v261"),
	}, nil); sErr != nil {
		t.Fatalf("StartTaskAttempt: %v", sErr)
	}

	// Build two independent Kanban clients (Client 1 & Client 2) viewing the same Core.
	sb1 := NewSidebarManager(NewFakeWebViewBackend())
	kb1, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb1,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "desktop-1"},
		Workspace:   ws.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp 1: %v", err)
	}
	sb2 := NewSidebarManager(NewFakeWebViewBackend())
	kb2, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb2,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "desktop-2"},
		Workspace:   ws.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp 2: %v", err)
	}
	if _, err := kb1.Open(ctx, false); err != nil {
		t.Fatalf("kb1.Open: %v", err)
	}
	if _, err := kb2.Open(ctx, false); err != nil {
		t.Fatalf("kb2.Open: %v", err)
	}

	// 1. Both clients inspect the same background segment -> read-only viewing NEVER preempts or bumps ControlVersion!
	insp1, err := kb1.InspectTaskSegment(ctx, task.ID)
	if err != nil {
		t.Fatalf("kb1.InspectTaskSegment: %v", err)
	}
	insp2, err := kb2.InspectTaskSegment(ctx, task.ID)
	if err != nil {
		t.Fatalf("kb2.InspectTaskSegment: %v", err)
	}
	if !insp1.ReadOnly || !insp2.ReadOnly || insp1.Branch.TakenOver || insp2.Branch.TakenOver {
		t.Fatalf("viewing segment must remain read-only and non-preempting: insp1=%+v insp2=%+v", insp1.Branch, insp2.Branch)
	}
	initialCtrlVer := insp1.Branch.ControlVersion
	if insp2.Branch.ControlVersion != initialCtrlVer {
		t.Fatalf("viewing must not bump ControlVersion: %d vs %d", initialCtrlVer, insp2.Branch.ControlVersion)
	}

	// 2. Soft steer and hard --interrupt steer from foreground (D164):
	//    neither seals the segment nor pulls it back to foreground HEAD(main).
	softRes, err := kb1.SteerTaskSegment(ctx, task.ID, "请顺便把空状态图标一并对齐", false, &initialCtrlVer)
	if err != nil {
		t.Fatalf("SteerTaskSegment soft: %v", err)
	}
	if softRes.Segment.PendingSteers < 1 || softRes.Segment.IsTerminal() {
		t.Fatalf("soft steer should queue pending steer on active segment: %+v", softRes.Segment)
	}

	hardRes, err := kb1.SteerTaskSegment(ctx, task.ID, "改用 CSS Grid 布局，先核对未提交改动", true, &initialCtrlVer)
	if err != nil {
		t.Fatalf("SteerTaskSegment interrupt: %v", err)
	}
	if hardRes.Segment.IsTerminal() {
		t.Fatalf("hard steer --interrupt must NOT seal segment: %+v", hardRes.Segment)
	}
	cardAfterInterrupt, _ := kb1.Card(task.ID)
	if cardAfterInterrupt.DisplayPhase != KanbanPhaseSteeringInterrupt || cardAfterInterrupt.StatusLabelZH != "打断转向中" {
		t.Fatalf("expected KanbanPhaseSteeringInterrupt ('打断转向中'), distinct from cancelling/cancelled; got %+v", cardAfterInterrupt)
	}
	if cardAfterInterrupt.Cancelling || cardAfterInterrupt.Status == "cancelled" {
		t.Fatalf("hard steer --interrupt must NOT mark task cancelling/cancelled: %+v", cardAfterInterrupt)
	}

	// 3. Master on Client 1 takes over segment with expectedControlVersion -> succeeds and bumps ControlVersion!
	takeRes, err := kb1.TakeoverTaskSegment(ctx, task.ID, initialCtrlVer, "master:desktop-1", "主人亲自补充 UI 细节")
	if err != nil {
		t.Fatalf("TakeoverTaskSegment: %v", err)
	}
	ctrlVerAfterTakeover := takeRes.Branch.ControlVersion
	if !takeRes.Branch.TakenOver || ctrlVerAfterTakeover <= initialCtrlVer {
		t.Fatalf("expected TakenOver=true and bumped ControlVersion > %d, got %+v", initialCtrlVer, takeRes.Branch)
	}

	// 4. Concurrency / exclusivity checks while taken over:
	//    (a) Client 2 attempting takeover with stale ControlVersion -> rejected (version_conflict)!
	if _, staleErr := kb2.TakeoverTaskSegment(ctx, task.ID, initialCtrlVer, "master:desktop-2", "stale takeover"); staleErr == nil {
		t.Fatal("expected stale ControlVersion takeover from Client 2 to be rejected")
	}
	//    (b) Parent branch agent attempting to send message or steer taken-over segment -> rejected (takeover_active)!
	parentCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        parentGrant.SegmentID + "/" + parentGrant.AttemptID,
		SegmentID: parentGrant.SegmentID,
		AttemptID: parentGrant.AttemptID,
		Scope:     parentGrant.Scope,
		Workspace: ws.ID,
	}
	for _, intr := range []bool{false, true} {
		parentSteerRaw, _ := json.Marshal(model.SegmentSteerRequest{
			TargetSegmentID: fork.Segment.SegmentID,
			Text:            "父会话试图在主人接管期间插话",
			Interrupt:       intr,
		})
		if _, pErr := eng.ExecuteAction(ctx, parentCaller, model.ActionInvokeRequest{
			Action:    model.ActionSegmentSteer,
			TargetID:  fork.Segment.SegmentID,
			Workspace: ws.ID,
			Params:    parentSteerRaw,
		}); pErr == nil || pErr.Code != "takeover_active" {
			t.Fatalf("expected parent steer (interrupt=%v) rejected with takeover_active while master holds takeover, got %v", intr, pErr)
		}
	}
	if _, pmErr := eng.SendSegmentMessage(ctx, parentCaller, model.SegmentMessageRequest{
		SegmentID: fork.Segment.SegmentID,
		Text:      "父会话试图在主人接管期间发消息",
	}); pmErr == nil || pmErr.Code != "takeover_active" {
		t.Fatalf("expected parent message rejected with takeover_active while master holds takeover, got %v", pmErr)
	}

	// 5. Master sends direct master message into the taken-over segment (exact words preserved).
	masterReqText := "把按钮圆角改成 10px 并保留键盘焦点环"
	msgRes, err := kb1.SendMasterMessageToSegment(ctx, task.ID, masterReqText, &ctrlVerAfterTakeover)
	if err != nil {
		t.Fatalf("SendMasterMessageToSegment: %v", err)
	}
	if msgRes.Message.Speaker != model.SpeakerMaster {
		t.Fatalf("expected SpeakerMaster provenance, got %s", msgRes.Message.Speaker)
	}

	// 6. Simulate Client 1 disconnect (close) and reconnect (reopen + sync from Core) -> sees live takeover state,
	//    then releases control back to Dot -> Core bumps Task.Version and syncs master requirements!
	kb1.Close()
	if _, err := kb1.Open(ctx, false); err != nil {
		t.Fatalf("kb1 reconnect Open: %v", err)
	}
	reconnectedCard, _ := kb1.Card(task.ID)
	if !reconnectedCard.TakenOver || reconnectedCard.ControlVersion != ctrlVerAfterTakeover {
		t.Fatalf("reconnected Kanban must observe exact live controller/version (%d), got %+v", ctrlVerAfterTakeover, reconnectedCard)
	}
	taskVerBeforeRelease := reconnectedCard.Version

	relRes, err := kb1.ReleaseTaskSegment(ctx, task.ID, reconnectedCard.ControlVersion, masterReqText)
	if err != nil {
		t.Fatalf("ReleaseTaskSegment: %v", err)
	}
	if relRes.Branch.TakenOver || relRes.Branch.ControlVersion <= ctrlVerAfterTakeover {
		t.Fatalf("expected released branch with bumped ControlVersion, got %+v", relRes.Branch)
	}
	if relRes.Task == nil || relRes.Task.Version <= taskVerBeforeRelease || !strings.Contains(relRes.Task.ProgressNote, masterReqText) {
		t.Fatalf("release must bump Task.Version (>%d) and sync master requirement so parent receives updated task: %+v", taskVerBeforeRelease, relRes.Task)
	}

	// Verify Client 2 syncing from Core sees the released controller and updated task version/requirements!
	if _, err := kb2.SyncFromCore(ctx); err != nil {
		t.Fatalf("kb2.SyncFromCore: %v", err)
	}
	c2AfterRel, _ := kb2.Card(task.ID)
	if c2AfterRel.TakenOver || c2AfterRel.Version != relRes.Task.Version || !strings.Contains(c2AfterRel.ProgressNote, masterReqText) {
		t.Fatalf("Client 2 did not converge to released state & updated task progress: %+v", c2AfterRel)
	}
}

// V2-77: Connect persistent failure-summary reflex to REAL P2-10 task facts
// (created via ActionTaskCreate and failed via real P2-10 HandleTaskAttemptFailure
// & ReceiveExternalTaskEvent), dry-run, save as daily 08:00 schedule, seal origin
// segment, disable all models, fire scheduled run (0 model calls), switch SAME
// rule to task.failed event trigger (unschedules daily timer, no replay of old
// results, deduplicates duplicate events, survives Core restart with 0 inference).
func TestP216_V277_RealP210TasksPersistentReflexFailureSummaryZeroInference(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		tokyo = time.FixedZone("UTC+9", 9*3600)
	}
	startTime := time.Date(2026, 12, 20, 7, 55, 0, 0, tokyo)
	clk := newP216Clock(startTime)
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, 15*time.Millisecond)
	engClosed := false
	defer func() {
		if !engClosed {
			_ = eng.Close()
		}
	}()
	owner := p216Owner()

	ws, _, wErr := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "proj-v277",
		RootPath:    filepath.Join(dataDir, "repo-v277"),
	})
	if wErr != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", wErr)
	}

	// Seed REAL P2-10 tasks and fail them through real P2-10 pathways (not mock stubs!).
	// Task 1: internal task hitting quota exhausted -> waiting_judge with failure_reason.
	tQuota := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "p210-quota-1",
		WorkspaceID: ws.ID,
		Title:       "实时任务：额度耗尽",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	if _, _, aErr := eng.StartTaskAttempt(owner, tQuota.ID, model.TaskAttempt{
		Harness: model.HarnessClaude,
		Model:   "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt tQuota: %v", aErr)
	}
	if _, fErr := eng.HandleTaskAttemptFailure(ctx, owner, tQuota.ID, model.TaskRetryRequest{
		ErrorText: "insufficient_quota",
	}); fErr != nil {
		t.Fatalf("HandleTaskAttemptFailure tQuota: %v", fErr)
	}

	// Task 2: internal task hitting permission denied -> blocked with failure_reason.
	tPerm := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "p210-perm-1",
		WorkspaceID: ws.ID,
		Title:       "实时任务：权限拒绝",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	if _, _, aErr := eng.StartTaskAttempt(owner, tPerm.ID, model.TaskAttempt{
		Harness: model.HarnessClaude,
		Model:   "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt tPerm: %v", aErr)
	}
	if _, fErr := eng.HandleTaskAttemptFailure(ctx, owner, tPerm.ID, model.TaskRetryRequest{
		ErrorText: "permission denied",
	}); fErr != nil {
		t.Fatalf("HandleTaskAttemptFailure tPerm: %v", fErr)
	}

	// Task 3: external task failing via ReceiveExternalTaskEvent -> blocked with failure_reason.
	_ = p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "p210-ext-fail-1",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: ws.ID,
		Title:       "外部 CI 任务失败",
		ExternalRef: &model.ExternalTaskRef{
			Connection:    "CI",
			RemoteID:      "99",
			SupportsQuery: true,
			RemoteStatus:  "running",
		},
	})
	if _, eErr := eng.ReceiveExternalTaskEvent("CI", "99", core.ExternalTaskEvent{
		EventID:   "ci-99-fail",
		RemoteSeq: 1,
		Status:    "failed",
		Evidence:  "permission denied",
	}); eErr != nil {
		t.Fatalf("ReceiveExternalTaskEvent failed: %v", eErr)
	}

	// Task 4: healthy in_progress task (must NOT be counted in failure summary).
	_ = p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "p210-ok-1",
		WorkspaceID: ws.ID,
		Title:       "正常执行中的任务",
	})

	// Create an originating segment and later seal it to prove long-term owner grant outlives origin segment!
	origFork := p216ForkTaskSegment(t, eng, ws.ID, "branch/v277-origin", "", filepath.Join(dataDir, "wt-origin"), model.HarnessClaude, "claude-sonnet")

	// Disable ALL models before dry-run, saving, scheduling, and event triggering!
	acp.disableAll.Store(true)
	startsBeforeDisable := acp.starts.Load()

	// Owner creates durable long-term grant (task.list + notify, zero write).
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "Owner long-term grant for proj-v277 failure summaries",
		Workspace:      ws.ID,
		AllowedActions: []model.ActionName{model.ActionTaskList},
		AllowNotify:    true,
		AllowWrite:     false,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	plan := BuildRealTaskFailureSummaryPlan(ws.ID)

	// 1. Save summary rule as daily 08:00 schedule (saving must NOT replay old results!).
	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:            "P2-10 真实任务失败汇总",
		OriginSegmentID: origFork.Segment.SegmentID,
		SourceRunID:     "trial-run-p216",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "daily 08:00",
			Timezone: tokyo.String(),
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      ws.ID,
			RelativeWindow: "7d",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionTaskList},
		},
		Plan: plan,
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "每日任务失败汇总",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if runs, _ := eng.ListReflexRuleRuns(owner, rule.ID); len(runs) != 0 {
		t.Fatalf("saving rule must not replay old results, got %d runs", len(runs))
	}

	// 2. Dry-run against REAL P2-10 tasks -> verifies exact grouped failure counts with 0 side effects & 0 model calls!
	trial, trErr := eng.TestRunReflexRule(ctx, owner, rule.ID, model.ReflexTrialRequest{GrantID: grant.ID})
	if trErr != nil {
		t.Fatalf("TestRunReflexRule: %v", trErr)
	}
	if !trial.DryRun || trial.SideEffects != 0 || trial.ModelCalls != 0 || !trial.Eligible || !trial.AuthOK {
		t.Fatalf("unexpected dry-run report: %+v", trial)
	}
	groupSum, ok := trial.SummaryPreview.(model.ReflexGroupSummary)
	if !ok {
		t.Fatalf("expected ReflexGroupSummary preview, got %T (%#v)", trial.SummaryPreview, trial.SummaryPreview)
	}
	if groupSum.TotalMatched != 3 || groupSum.Groups["insufficient_quota"] != 1 || groupSum.Groups["permission denied"] != 2 {
		t.Fatalf("expected 3 real failed P2-10 tasks (1 insufficient_quota, 2 permission denied), got %+v", groupSum)
	}

	// 3. Enable daily rule, seal originating segment, and advance clock past 08:00 -> fires with 0 model calls!
	if _, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); enErr != nil {
		t.Fatalf("EnableReflexRule: %v", enErr)
	}
	if _, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID:     origFork.Segment.SegmentID,
		HandoffSource: "core-checkpoint",
		Summary:       "originating segment sealed and exited",
	}); sealErr != nil {
		t.Fatalf("SealSegment origin: %v", sealErr)
	}

	clk.Set(time.Date(2026, 12, 20, 8, 1, 0, 0, tokyo))
	p216WaitUntil(t, 3*time.Second, func() bool {
		runs, _ := eng.ListReflexRuleRuns(owner, rule.ID)
		for _, r := range runs {
			if r.Status == model.ReflexRuleRunSucceeded {
				return true
			}
		}
		return false
	}, "daily reflex rule firing after origin segment sealed")

	runsAfterDaily, _ := eng.ListReflexRuleRuns(owner, rule.ID)
	if len(runsAfterDaily) != 1 || !runsAfterDaily[0].NotificationSent || strings.TrimSpace(runsAfterDaily[0].HistoryMsgID) == "" {
		t.Fatalf("expected exactly 1 confirmed daily run with delivered notification & HistoryMsgID, got %+v", runsAfterDaily)
	}

	// 4. Switch SAME rule to task.failed event trigger -> daily timer unscheduled, no replay of old results!
	evTrigger := model.ReflexTriggerSpec{
		Kind:      model.ReflexTriggerEvent,
		EventType: "task.failed",
	}
	updatedRule, upErr := eng.UpdateReflexRule(owner, rule.ID, model.ReflexRuleUpdateRequest{
		Trigger: &evTrigger,
	})
	if upErr != nil {
		t.Fatalf("UpdateReflexRule to event trigger: %v", upErr)
	}
	if updatedRule.Trigger.Kind != model.ReflexTriggerEvent || !updatedRule.NextFireAt.IsZero() {
		t.Fatalf("switching to event trigger must unschedule daily timer: %+v", updatedRule)
	}

	// Advance clock to next day 08:01 and wait briefly -> old daily trigger must NOT fire!
	clk.Set(time.Date(2026, 12, 21, 8, 1, 0, 0, tokyo))
	time.Sleep(80 * time.Millisecond)
	runsBeforeEvent, _ := eng.ListReflexRuleRuns(owner, rule.ID)
	if len(runsBeforeEvent) != 1 {
		t.Fatalf("old daily schedule must not fire after switching to event trigger; runs=%d", len(runsBeforeEvent))
	}

	// 5. Deliver task.failed event twice with same EventID -> fires ONCE, duplicate deduplicated!
	failEv := model.ReflexEvent{
		EventID:   "evt-p210-fail-dedup-1",
		Kind:      "task.failed",
		Workspace: ws.ID,
		TargetID:  tQuota.ID,
		Data: map[string]any{
			"task_id":        tQuota.ID,
			"failure_reason": "insufficient_quota",
		},
	}
	disp1, dErr1 := eng.DispatchReflexEvent(ctx, owner, failEv)
	if dErr1 != nil || len(disp1.Runs) != 1 || disp1.Runs[0].Status != model.ReflexRuleRunSucceeded || !disp1.Runs[0].NotificationSent || strings.TrimSpace(disp1.Runs[0].HistoryMsgID) == "" || disp1.ModelCalls != 0 {
		t.Fatalf("expected 1 succeeded execution with notification delivery & 0 model calls on first task.failed event, got res=%+v err=%v", disp1, dErr1)
	}
	disp2, dErr2 := eng.DispatchReflexEvent(ctx, owner, failEv)
	if dErr2 != nil || len(disp2.Runs) != 1 || disp2.Runs[0].Status != model.ReflexRuleRunSkipped || disp2.ModelCalls != 0 {
		t.Fatalf("expected duplicate task.failed event skipped/deduplicated, got res=%+v err=%v", disp2, dErr2)
	}

	// 6. Restart Core with all models STILL disabled -> rule & dedup state survive, 0 inference calls total!
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	engClosed = true
	eng2 := startP216Engine(t, dataDir, clk, acp, 15*time.Millisecond)
	defer func() { _ = eng2.Close() }()

	disp3, dErr3 := eng2.DispatchReflexEvent(ctx, owner, failEv)
	if dErr3 != nil || len(disp3.Runs) != 1 || disp3.Runs[0].Status != model.ReflexRuleRunSkipped || disp3.ModelCalls != 0 {
		t.Fatalf("deduplication must survive Core restart, got res=%+v err=%v", disp3, dErr3)
	}
	// Fresh post-restart event must actually execute & deliver a notification with 0 model inference!
	freshEv := failEv
	freshEv.EventID = "evt-p210-fail-post-restart-2"
	disp4, dErr4 := eng2.DispatchReflexEvent(ctx, owner, freshEv)
	if dErr4 != nil || len(disp4.Runs) != 1 || disp4.Runs[0].Status != model.ReflexRuleRunSucceeded || !disp4.Runs[0].NotificationSent || strings.TrimSpace(disp4.Runs[0].HistoryMsgID) == "" || disp4.ModelCalls != 0 {
		t.Fatalf("fresh post-restart event must execute & notify with 0 model calls, got res=%+v err=%v", disp4, dErr4)
	}
	if acp.starts.Load() != startsBeforeDisable || acp.prompts.Load() != 0 {
		t.Fatalf("expected STRICT ZERO model starts/inference requests after disabling models in V2-77, got newStarts=%d prompts=%d", acp.starts.Load()-startsBeforeDisable, acp.prompts.Load())
	}
}

// End-to-end verification of Kanban interactive WebView commands (HandleViewCommand
// channel/origin/privileged security checks), live Core event push to mounted WebView,
// and localhost HTTP IPC via RemoteKanbanGateway.
func TestP216_ViewCommandSecurityAndHTTP_RemoteBridgeEndToEnd(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	acp.disableAll.Store(true)
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour)
	defer func() { _ = eng.Close() }()

	task := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:    "task-http-1",
		Title: "HTTP IPC 看板端到端验证",
	})

	rb, err := NewRemoteBridge(ctx, RemoteBridgeOptions{
		DataDir: dataDir,
		Kind:    model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge: %v", err)
	}
	defer func() { _ = rb.Close() }()

	st := NewState(rb)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar: st.Sidebar(),
		State:   st,
		Gateway: NewRemoteKanbanGateway(rb),
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp remote: %v", err)
	}
	stopSub := kb.SubscribeToCore(ctx, rb)
	defer stopSub()

	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("kb.Open remote: %v", err)
	}
	binding, ok := st.Sidebar().BindingFor(KanbanAppID)
	if !ok {
		t.Fatal("expected live Kanban ViewBinding")
	}

	// Verify rendered HTML contains interactive buttons, stable data-task-id, CSP, and zero secret leaks!
	htmlDoc := fakeWV.Instances()[0].HTML()
	if !strings.Contains(htmlDoc, `data-task-id="task-http-1"`) ||
		!strings.Contains(htmlDoc, `data-kanban-action="cancel"`) ||
		!strings.Contains(htmlDoc, `Content-Security-Policy`) {
		t.Fatalf("rendered Kanban HTML missing interactive buttons/task-id/CSP")
	}
	if strings.Contains(htmlDoc, binding.ChannelToken) || strings.Contains(htmlDoc, "Bearer ") {
		t.Fatal("rendered Kanban HTML must NEVER embed raw ChannelToken or Bearer tokens")
	}

	// Privileged forbidden actions rejected immediately.
	if _, err := kb.HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		Action:       string(ViewActionWriteMainQueue),
	}); !errors.Is(err, ErrViewPrivilegedForbidden) {
		t.Fatalf("expected ErrViewPrivilegedForbidden, got %v", err)
	}

	// Wrong origin rejected.
	if _, err := kb.HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       "https://evil.invalid",
		ChannelToken: binding.ChannelToken,
		Action:       "cancel",
		TaskID:       task.ID,
	}); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected ErrViewOriginMismatch, got %v", err)
	}

	// Live Core update pushes automatically via SubscribeToCore to the mounted WebView DOM!
	updRaw, _ := json.Marshal(model.TaskUpdateRequest{ProgressNote: strPtrP216("SSE_PUSHED_PROGRESS_NOTE")})
	if _, uErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action:   model.ActionTaskUpdate,
		TargetID: task.ID,
		Params:   updRaw,
	}); uErr != nil {
		t.Fatalf("task.update: %v", uErr)
	}
	p216WaitUntil(t, 3*time.Second, func() bool {
		return strings.Contains(fakeWV.Instances()[0].HTML(), "SSE_PUSHED_PROGRESS_NOTE")
	}, "live Core event pushed to mounted Kanban WebView HTML")

	// Valid interactive cancel command via HTTP RemoteKanbanGateway succeeds!
	res, err := kb.HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		Action:       "cancel",
		TaskID:       task.ID,
		Reason:       "cancel via interactive webview button",
	})
	if err != nil {
		t.Fatalf("HandleViewCommand cancel over HTTP: %v", err)
	}
	out := res.(KanbanCancelOutcome)
	if out.FinalStatus != "cancelled" || !out.Confirmed {
		t.Fatalf("expected confirmed cancelled over HTTP RemoteKanbanGateway, got %+v", out)
	}

	// Verify HTTP error status mapping on stale/completed conflict.
	staleVer := 1
	_, conflictErr := kb.CancelTaskFromKanban(ctx, task.ID, &staleVer, "stale")
	var kErr *KanbanActionError
	if !errors.As(conflictErr, &kErr) || kErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 KanbanActionError over HTTP, got %v", conflictErr)
	}
}

func strPtrP216(s string) *string { return &s }

type p216FailingCancelGateway struct {
	inner      KanbanCoreGateway
	failCancel error
}

func (g *p216FailingCancelGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	if req.Action == model.ActionTaskCancel && g.failCancel != nil {
		return model.ActionInvokeResponse{}, g.failCancel
	}
	return g.inner.InvokeAction(ctx, caller, req)
}

// Regression suite covering all 8 PR #75 review items:
//  1. RenderKanbanHTML <-> HandleViewCommand full action parity (view_segment, inspect, refresh, report, complete, retry, takeover)
//  2. ApplyEvent workspace filtering (tasks/segments/branches from other workspaces never leak)
//  3. ApplyEvent monotonic ControlVersion fencing (stale v1 segment event never regresses v2 takeover)
//  4. executeManagedCancel error rollback restores AvailableActions
//  5. RenderKanbanHTML text input + JS text wiring for steer_soft / steer_interrupt / master_message / report
//  6. Open() preserves selectedTaskID when reusing an already-open panel
//  7. "failed" tasks map to KanbanPhaseFailed ("已失败") with failure-recovery actions
//  8. ResolveQueryRef & CancelTaskFromChat reject invalidated/closed/refreshed/unknown frozen refs with ErrKanbanRefExpired / ErrKanbanRefNotFound
func TestP216_ReviewRegressions(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		yes := true
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() { _ = eng.Close() }()

	wsAlpha, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-reg-alpha",
		RootPath:    filepath.Join(dataDir, "repo-alpha"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace alpha: %v", err)
	}
	wsBeta, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-reg-beta",
		RootPath:    filepath.Join(dataDir, "repo-beta"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace beta: %v", err)
	}

	// Seed internal task + external task + legacy "failed" task in wsAlpha, plus an unrelated task in wsBeta.
	intTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-reg-int",
		WorkspaceID: wsAlpha.ID,
		BranchRef:   "task/reg-int",
		Title:       "动作一致性验证任务",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	fork := p216ForkTaskSegment(t, eng, wsAlpha.ID, "task/reg-int", intTask.ID, filepath.Join(dataDir, "wt-reg"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), intTask.ID, model.TaskAttempt{
		SegmentID:    fork.Segment.SegmentID,
		BranchRef:    fork.Branch.Ref,
		Harness:      model.HarnessClaude,
		Model:        "claude-sonnet",
		WorktreePath: filepath.Join(dataDir, "wt-reg"),
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt: %v", aErr)
	}

	extTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-reg-ext",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: wsAlpha.ID,
		Title:       "外部刷新验证任务",
		ExternalRef: &model.ExternalTaskRef{
			Connection:    "CI",
			RemoteID:      "77",
			SupportsQuery: true,
			RemoteStatus:  "running",
		},
	})
	eng.SetExternalTaskClient(&p216ExternalClient{
		onQuery: func(_ context.Context, _ model.ExternalTaskRef) (core.ExternalTaskState, error) {
			return core.ExternalTaskState{RemoteStatus: "running", RemoteSeq: 2, Evidence: "ci_checked_ok"}, nil
		},
	})

	failedTask := eng.RegisterTask(model.ManagedTask{
		ID:            "task-reg-failed",
		Workspace:     wsAlpha.ID,
		Title:         "旧版失败状态任务",
		Status:        "failed",
		FailureReason: "quota_exceeded",
	})
	otherWSTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-reg-beta",
		WorkspaceID: wsBeta.ID,
		Title:       "其他工作空间任务",
	})

	flakyGW := &p216FailingCancelGateway{inner: &p216EngineGateway{eng: eng}}
	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	sb := st.Sidebar()
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     sb,
		State:       st,
		Gateway:     flakyGW,
		OwnerCaller: p216Owner(),
		Workspace:   wsAlpha.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("kb.Open: %v", err)
	}

	// Fix #7: "failed" task must project as KanbanPhaseFailed ("已失败") with failure-recovery actions, NOT in_progress.
	fCard, ok := kb.Card(failedTask.ID)
	if !ok || fCard.DisplayPhase != KanbanPhaseFailed || fCard.StatusLabelZH != "已失败" {
		t.Fatalf("expected failed task to map to KanbanPhaseFailed ('已失败'), got %+v", fCard)
	}
	for _, badAct := range []string{"complete", "report"} {
		for _, a := range fCard.AvailableActions {
			if a == badAct {
				t.Fatalf("failed task should not expose active action %q: %+v", badAct, fCard.AvailableActions)
			}
		}
	}

	// Fix #2: ApplyEvent must ignore tasks from other workspaces (wsBeta must NEVER leak into wsAlpha Kanban!).
	if _, exists := kb.Card(otherWSTask.ID); exists {
		t.Fatalf("other workspace task %s leaked during SyncFromCore", otherWSTask.ID)
	}
	leaked, reason := kb.ApplyEvent(model.Event{
		Kind: model.EventTaskChanged,
		Task: &otherWSTask,
	})
	if leaked || reason != "workspace_filtered" {
		t.Fatalf("expected other workspace event filtered, got applied=%v reason=%q", leaked, reason)
	}
	if _, exists := kb.Card(otherWSTask.ID); exists {
		t.Fatalf("other workspace task %s leaked into workspace-filtered Kanban via ApplyEvent", otherWSTask.ID)
	}

	// Fix #5: HTML must render text input for cards with steer/report/message actions and wire text in JS payload.
	htmlDoc := kb.RenderHTML(false)
	if !strings.Contains(htmlDoc, `data-kanban-input="task-reg-int"`) || !strings.Contains(htmlDoc, `payload.text = text`) {
		t.Fatalf("expected Kanban HTML to render text input and wire text into dispatch payload")
	}

	// Fix #6: Open() on an already-open panel preserves SelectedTaskID() so FreezeSelectedTaskRef keeps working!
	st.Sidebar().RegisterBuiltinSampleApps()
	if _, err := kb.SelectCard(intTask.ID); err != nil {
		t.Fatalf("SelectCard intTask: %v", err)
	}
	if _, err := st.OpenSideApp(SampleAppSettingsID); err != nil {
		t.Fatalf("switch to settings: %v", err)
	}
	if _, err := kb.Open(ctx, false); err != nil {
		t.Fatalf("re-activate open Kanban via Open(): %v", err)
	}
	if kb.SelectedTaskID() != intTask.ID {
		t.Fatalf("Open() on already-open panel cleared SelectedTaskID: got %q want %q", kb.SelectedTaskID(), intTask.ID)
	}
	frozenBeforeRefresh, err := kb.FreezeSelectedTaskRef("req-reg-freeze-1")
	if err != nil {
		t.Fatalf("FreezeSelectedTaskRef after Open() re-activation failed: %v", err)
	}

	// Fix #8: Refreshing/closing Kanban invalidates frozen refs -> BOTH ResolveQueryRef & CancelTaskFromChat return ErrKanbanRefExpired!
	if _, err := kb.Refresh(ctx, false); err != nil {
		t.Fatalf("kb.Refresh: %v", err)
	}
	if _, qErr := kb.ResolveQueryRef(frozenBeforeRefresh.RequestID); !errors.Is(qErr, ErrKanbanRefExpired) {
		t.Fatalf("expected ErrKanbanRefExpired from ResolveQueryRef after refresh, got %v", qErr)
	}
	if _, cErr := kb.CancelTaskFromChat(ctx, frozenBeforeRefresh, "should fail expired"); !errors.Is(cErr, ErrKanbanRefExpired) {
		t.Fatalf("expected ErrKanbanRefExpired from CancelTaskFromChat after refresh, got %v", cErr)
	}
	// Unknown/forged frozen ref must also be rejected.
	if _, cErr := kb.CancelTaskFromChat(ctx, &KanbanTaskRef{RequestID: "forged-req", TaskID: intTask.ID, ExpectedVersion: 1}, "forged"); !errors.Is(cErr, ErrKanbanRefNotFound) {
		t.Fatalf("expected ErrKanbanRefNotFound for unknown frozen ref, got %v", cErr)
	}

	// Fix #4: Failed cancel rollback must restore AvailableActions (not stay stuck on ["verify"]).
	beforeCancelCard, _ := kb.Card(intTask.ID)
	flakyGW.failCancel = errors.New("transient ipc timeout")
	if _, failErr := kb.CancelTaskFromKanban(ctx, intTask.ID, nil, "will fail"); failErr == nil {
		t.Fatal("expected transient cancel error")
	}
	flakyGW.failCancel = nil
	afterRollbackCard, _ := kb.Card(intTask.ID)
	if afterRollbackCard.DisplayPhase != beforeCancelCard.DisplayPhase || len(afterRollbackCard.AvailableActions) != len(beforeCancelCard.AvailableActions) {
		t.Fatalf("cancel error rollback failed to restore AvailableActions: before=%v after=%v", beforeCancelCard.AvailableActions, afterRollbackCard.AvailableActions)
	}

	// Fix #3: Stale segment event (lower ControlVersion v1) must NOT regress a v2 taken-over card!
	takeRes, err := kb.TakeoverTaskSegment(ctx, intTask.ID, 1, "master:owner", "takeover v1->v2")
	if err != nil {
		t.Fatalf("TakeoverTaskSegment: %v", err)
	}
	if !takeRes.Branch.TakenOver || takeRes.Branch.ControlVersion < 2 {
		t.Fatalf("expected TakenOver=true v>=2, got %+v", takeRes.Branch)
	}
	staleSeg := takeRes.Segment
	staleSeg.TakenOver = false
	staleSeg.Controller = "dot"
	staleSeg.ControlVersion = 1 // strictly older!
	segApplied, segReason := kb.ApplyEvent(model.Event{
		Kind:    model.EventSegmentChanged,
		Segment: &staleSeg,
	})
	if segApplied || !strings.Contains(segReason, "stale_segment_control_version") {
		t.Fatalf("expected stale v1 segment event rejected, got applied=%v reason=%q", segApplied, segReason)
	}
	cardAfterStaleSeg, _ := kb.Card(intTask.ID)
	if !cardAfterStaleSeg.TakenOver || cardAfterStaleSeg.ControlVersion != takeRes.Branch.ControlVersion {
		t.Fatalf("stale v1 segment event regressed taken-over v%d card: %+v", takeRes.Branch.ControlVersion, cardAfterStaleSeg)
	}

	// Fix #1: Every rendered action name must be recognized and dispatched by HandleViewCommand (zero ErrViewActionForbidden)!
	binding, ok := sb.BindingFor(KanbanAppID)
	if !ok {
		t.Fatal("expected live Kanban binding")
	}
	mkCmd := func(action, taskID, text, reason string) KanbanViewCommand {
		return KanbanViewCommand{
			ViewID:       binding.ViewID,
			NavEpoch:     binding.NavEpoch,
			Origin:       binding.Origin,
			ChannelToken: binding.ChannelToken,
			Action:       action,
			TaskID:       taskID,
			Text:         text,
			Reason:       reason,
		}
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("view_segment", intTask.ID, "", "")); err != nil {
		t.Fatalf("HandleViewCommand(view_segment) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("inspect", intTask.ID, "", "")); err != nil {
		t.Fatalf("HandleViewCommand(inspect) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("refresh", extTask.ID, "", "")); err != nil {
		t.Fatalf("HandleViewCommand(refresh external) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("report", intTask.ID, "进展更新：单测已补齐", "test_ok")); err != nil {
		t.Fatalf("HandleViewCommand(report) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("retry", intTask.ID, "", "503 temporarily unavailable")); err != nil {
		t.Fatalf("HandleViewCommand(retry) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("takeover", intTask.ID, "", "evaluate takeover")); err != nil {
		t.Fatalf("HandleViewCommand(takeover) failed: %v", err)
	}
	if _, err := kb.HandleViewCommand(ctx, mkCmd("complete", intTask.ID, "", "")); err != nil {
		t.Fatalf("HandleViewCommand(complete) failed: %v", err)
	}
	finalInt, _ := kb.Card(intTask.ID)
	if finalInt.Status != "completed" {
		t.Fatalf("expected task completed via HandleViewCommand(complete), got %+v", finalInt)
	}

	// --- Gemini App Review Round 2 regressions ---

	// Reg A: system-board AppID/Origin alignment + desktop runtime wiring (NewState(rb) auto-registers & opens Kanban, ApplyEvent forwards to DOM, native RPC rejects untrusted callers).
	if KanbanAppID != "system-board" || KanbanAppOrigin != "dorothy-app://system-board" {
		t.Fatalf("expected canonical system-board alignment, got appID=%q origin=%q", KanbanAppID, KanbanAppOrigin)
	}
	rb, err := NewRemoteBridge(ctx, RemoteBridgeOptions{
		DataDir: dataDir,
		Kind:    model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge: %v", err)
	}
	defer func() { _ = rb.Close() }()

	desktopState := NewState(rb)
	desktopWV := NewFakeWebViewBackend()
	desktopState.SetWebViewBackend(desktopWV)
	defer desktopState.Shutdown()

	foundBoardInCatalog := false
	for _, desc := range desktopState.Sidebar().Catalog() {
		if desc.AppID == KanbanAppID && desc.Trust == AppTrustSystem && desc.Origin == KanbanAppOrigin {
			foundBoardInCatalog = true
			break
		}
	}
	if !foundBoardInCatalog {
		t.Fatalf("NewState(rb) must auto-register %q (%s) in Sidebar catalog", KanbanAppID, KanbanAppOrigin)
	}
	boardSnap, err := desktopState.OpenSideApp(KanbanAppID)
	if err != nil {
		t.Fatalf("desktopState.OpenSideApp(system-board): %v", err)
	}
	if boardSnap.AppID != KanbanAppID || boardSnap.Origin != KanbanAppOrigin || len(desktopState.Kanban().Cards()) == 0 {
		t.Fatalf("expected OpenSideApp(system-board) to open & sync live Core tasks over RemoteBridge, snap=%+v cards=%d", boardSnap, len(desktopState.Kanban().Cards()))
	}
	desktopInsts := desktopWV.Instances()
	if len(desktopInsts) == 0 {
		t.Fatal("expected mounted WebView instance for system-board")
	}
	mountedHTML := desktopInsts[len(desktopInsts)-1].HTML()
	if !strings.Contains(mountedHTML, fmt.Sprintf(`data-view-id="%s"`, boardSnap.ViewID)) ||
		!strings.Contains(mountedHTML, fmt.Sprintf(`data-nav-epoch="%d"`, boardSnap.NavEpoch)) ||
		!strings.Contains(mountedHTML, fmt.Sprintf(`data-origin="%s"`, KanbanAppOrigin)) ||
		!strings.Contains(mountedHTML, `dorothyKanban.Dispatch`) {
		t.Fatalf("mounted Kanban HTML missing live binding metadata or native mygo dispatch hook")
	}
	if tok := strings.TrimSpace(rb.token); tok != "" && strings.Contains(mountedHTML, tok) {
		t.Fatal("mounted Kanban HTML leaked Core bearer token")
	}
	if bLive, ok := desktopState.Sidebar().BindingFor(KanbanAppID); ok && bLive.ChannelToken != "" && strings.Contains(mountedHTML, bLive.ChannelToken) {
		t.Fatal("mounted Kanban HTML leaked view ChannelToken")
	}
	// Verify State.ApplyEvent automatically forwards task updates into mounted Kanban DOM.
	pushedTask := model.ManagedTask{
		ID:        "task-reg-live-push",
		Workspace: wsAlpha.ID,
		Title:     "桌面状态事件自动推送任务",
		Status:    "in_progress",
		Version:   1,
		CreatedAt: clk.Now().UTC(),
		UpdatedAt: clk.Now().UTC(),
	}
	desktopState.ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &pushedTask})
	if _, ok := desktopState.Kanban().Card(pushedTask.ID); !ok || !strings.Contains(desktopInsts[len(desktopInsts)-1].HTML(), pushedTask.ID) {
		t.Fatalf("State.ApplyEvent(EventTaskChanged) failed to update KanbanApp & mounted DOM")
	}
	// Verify HandleNativeWebViewMessage rejects nil callerPage and privileged actions.
	if _, nErr := desktopState.Kanban().HandleNativeWebViewMessage(ctx, fmt.Sprintf(`{"view_id":%q,"nav_epoch":%d,"origin":%q,"action":"select","task_id":%q}`, boardSnap.ViewID, boardSnap.NavEpoch, KanbanAppOrigin, pushedTask.ID), nil); !errors.Is(nErr, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim for nil callerPage, got %v", nErr)
	}
	if _, nErr := desktopState.Kanban().HandleNativeWebViewMessage(ctx, `{"action":"exec_shell"}`, nil); !errors.Is(nErr, ErrViewPrivilegedForbidden) {
		t.Fatalf("expected ErrViewPrivilegedForbidden for exec_shell native command, got %v", nErr)
	}

	// Reg B (Inline 1): Clearing PendingSteers==0 in ApplyEvent MUST revert DisplayPhase from steering_interrupt ("打断转向中") back to in_progress ("进行中").
	steerTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-reg-steer-clear",
		WorkspaceID: wsAlpha.ID,
		BranchRef:   "task/reg-steer-clear",
		Title:       "打断转向清除状态验证",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	steerFork := p216ForkTaskSegment(t, eng, wsAlpha.ID, "task/reg-steer-clear", steerTask.ID, filepath.Join(dataDir, "wt-steer-clear"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), steerTask.ID, model.TaskAttempt{
		SegmentID: steerFork.Segment.SegmentID,
		BranchRef: steerFork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt steerTask: %v", aErr)
	}
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore steerTask: %v", err)
	}
	if _, err := kb.SteerTaskSegment(ctx, steerTask.ID, "先改为处理接口校验", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment interrupt: %v", err)
	}
	sc1, _ := kb.Card(steerTask.ID)
	if sc1.DisplayPhase != KanbanPhaseSteeringInterrupt || sc1.StatusLabelZH != "打断转向中" {
		t.Fatalf("expected steering_interrupt after hard steer, got %+v", sc1)
	}
	clearedSeg := steerFork.Segment
	clearedSeg.PendingSteers = 0
	clearedSeg.ControlVersion = sc1.ControlVersion
	if applied, rsn := kb.ApplyEvent(model.Event{Kind: model.EventSegmentChanged, Segment: &clearedSeg}); !applied {
		t.Fatalf("expected PendingSteers==0 event applied, reason=%q", rsn)
	}
	sc2, _ := kb.Card(steerTask.ID)
	if sc2.SteeringInterrupt || sc2.DisplayPhase != KanbanPhaseInProgress || sc2.StatusLabelZH != "进行中" {
		t.Fatalf("expected DisplayPhase to revert to in_progress ('进行中') once PendingSteers==0, got %+v", sc2)
	}

	// Reg C (Inline 2): SyncFromCore returning stale branch/segment ControlVersion & RefVersion must NOT overwrite newer ApplyEvent state!
	newerSeg := clearedSeg
	newerSeg.ControlVersion = 5
	newerSeg.TakenOver = true
	newerSeg.Controller = "master:owner"
	if applied, rsn := kb.ApplyEvent(model.Event{Kind: model.EventSegmentControlChanged, Segment: &newerSeg}); !applied {
		t.Fatalf("ApplyEvent v5 takeover failed: %q", rsn)
	}
	if applied, rsn := kb.ApplyEvent(model.Event{
		Kind: model.EventBranchHeadChanged,
		BranchChange: &model.BranchHeadChange{
			BranchRef:    steerFork.Branch.Ref,
			NewSegmentID: newerSeg.SegmentID,
			RefVersion:   9,
			WorkspaceID:  wsAlpha.ID,
		},
	}); !applied {
		t.Fatalf("ApplyEvent branch v9 failed: %q", rsn)
	}
	staleGW := &p216StaleSyncGateway{
		inner: &p216EngineGateway{eng: eng},
		staleBranch: model.BranchRefState{
			Ref:            steerFork.Branch.Ref,
			HeadSegmentID:  newerSeg.SegmentID,
			RefVersion:     1,
			Controller:     "dot",
			TakenOver:      false,
			ControlVersion: 1,
			WorkspaceID:    wsAlpha.ID,
		},
		staleSegment: model.SegmentNode{
			SegmentID:      newerSeg.SegmentID,
			Ref:            steerFork.Branch.Ref,
			TaskID:         steerTask.ID,
			WorkspaceID:    wsAlpha.ID,
			Status:         model.SegmentStatusActive,
			Controller:     "dot",
			TakenOver:      false,
			ControlVersion: 1,
		},
	}
	kb.SetGateway(staleGW)
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore with stale branch/segment: %v", err)
	}
	scAfterSync, _ := kb.Card(steerTask.ID)
	if !scAfterSync.TakenOver || scAfterSync.Controller != "master:owner" || scAfterSync.ControlVersion < 5 {
		t.Fatalf("SyncFromCore regressed v5 taken-over card to stale v1: %+v", scAfterSync)
	}

	// Reg D (Inline 3): HandleViewCommand with Text (and empty Reason) passes text as Reason for cancel, retry, takeover, pause_segment, takeover_segment!
	recGW := &p216CapturingGateway{inner: &p216EngineGateway{eng: eng}}
	kb.SetGateway(recGW)
	reasonTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-reg-text-reason",
		WorkspaceID: wsAlpha.ID,
		BranchRef:   "task/reg-text-reason",
		Title:       "文本框作为 Reason 透传验证",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	reasonFork := p216ForkTaskSegment(t, eng, wsAlpha.ID, "task/reg-text-reason", reasonTask.ID, filepath.Join(dataDir, "wt-reason"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), reasonTask.ID, model.TaskAttempt{
		SegmentID: reasonFork.Segment.SegmentID,
		BranchRef: reasonFork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt reasonTask: %v", aErr)
	}
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore reasonTask: %v", err)
	}
	bCur, _ := sb.BindingFor(KanbanAppID)
	mkTextCmd := func(action string, expCtrl *int64, text string) KanbanViewCommand {
		return KanbanViewCommand{
			ViewID:                 bCur.ViewID,
			NavEpoch:               bCur.NavEpoch,
			Origin:                 bCur.Origin,
			ChannelToken:           bCur.ChannelToken,
			Action:                 action,
			TaskID:                 reasonTask.ID,
			ExpectedControlVersion: expCtrl,
			Text:                   text, // Reason intentionally empty (HTML inline input only sends text)!
		}
	}
	if _, err := kb.HandleViewCommand(ctx, mkTextCmd("pause_segment", nil, "临时暂停排查日志")); err != nil {
		t.Fatalf("HandleViewCommand(pause_segment via text): %v", err)
	}
	if !strings.Contains(recGW.lastParams(model.ActionSegmentPause), "临时暂停排查日志") {
		t.Fatalf("pause_segment did not forward cmd.Text as Reason: %s", recGW.lastParams(model.ActionSegmentPause))
	}
	rCard, _ := kb.Card(reasonTask.ID)
	cv := rCard.ControlVersion
	if _, err := kb.HandleViewCommand(ctx, mkTextCmd("takeover_segment", &cv, "主人接管排查")); err != nil {
		t.Fatalf("HandleViewCommand(takeover_segment via text): %v", err)
	}
	if !strings.Contains(recGW.lastParams(model.ActionSegmentTakeover), "主人接管排查") {
		t.Fatalf("takeover_segment did not forward cmd.Text as Reason: %s", recGW.lastParams(model.ActionSegmentTakeover))
	}
	if _, err := kb.HandleViewCommand(ctx, mkTextCmd("retry", nil, "503 upstream timeout")); err != nil {
		t.Fatalf("HandleViewCommand(retry via text): %v", err)
	}
	if !strings.Contains(recGW.lastParams(model.ActionTaskRetry), "503 upstream timeout") {
		t.Fatalf("retry did not forward cmd.Text as ErrorText: %s", recGW.lastParams(model.ActionTaskRetry))
	}
	if _, err := kb.HandleViewCommand(ctx, mkTextCmd("takeover", nil, "跨底座切换原因")); err != nil {
		t.Fatalf("HandleViewCommand(takeover via text): %v", err)
	}
	if !strings.Contains(recGW.lastParams(model.ActionTaskTakeover), "跨底座切换原因") {
		t.Fatalf("takeover did not forward cmd.Text as Reason: %s", recGW.lastParams(model.ActionTaskTakeover))
	}
	if _, err := kb.HandleViewCommand(ctx, mkTextCmd("cancel", nil, "用户填写取消原因")); err != nil {
		t.Fatalf("HandleViewCommand(cancel via text): %v", err)
	}
	if !strings.Contains(recGW.lastParams(model.ActionTaskCancel), "用户填写取消原因") {
		t.Fatalf("cancel did not forward cmd.Text as Reason: %s", recGW.lastParams(model.ActionTaskCancel))
	}
}

type p216StaleSyncGateway struct {
	inner        KanbanCoreGateway
	staleBranch  model.BranchRefState
	staleSegment model.SegmentNode
}

func (g *p216StaleSyncGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	switch req.Action {
	case model.ActionBranchList:
		return model.ActionInvokeResponse{Data: []model.BranchRefState{g.staleBranch}}, nil
	case model.ActionSegmentList:
		return model.ActionInvokeResponse{
			Data: model.SegmentListResponse{
				Branches: []model.BranchRefState{g.staleBranch},
				Segments: []model.SegmentNode{g.staleSegment},
			},
		}, nil
	default:
		return g.inner.InvokeAction(ctx, caller, req)
	}
}

type p216CapturingGateway struct {
	inner  KanbanCoreGateway
	mu     sync.Mutex
	params map[model.ActionName]string
}

func (g *p216CapturingGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	g.mu.Lock()
	if g.params == nil {
		g.params = make(map[model.ActionName]string)
	}
	g.params[req.Action] = string(req.Params)
	g.mu.Unlock()
	return g.inner.InvokeAction(ctx, caller, req)
}

func (g *p216CapturingGateway) lastParams(action model.ActionName) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.params[action]
}

type p216CallerRecordingGateway struct {
	inner   KanbanCoreGateway
	mu      sync.Mutex
	callers map[model.ActionName]model.CallerIdentity
}

func (g *p216CallerRecordingGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	g.mu.Lock()
	if g.callers == nil {
		g.callers = make(map[model.ActionName]model.CallerIdentity)
	}
	g.callers[req.Action] = caller
	g.mu.Unlock()
	return g.inner.InvokeAction(ctx, caller, req)
}

func (g *p216CallerRecordingGateway) lastCaller(action model.ActionName) model.CallerIdentity {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.callers[action]
}

// Regression suite covering all Margo Round 2 integration review items on PR #75:
//  1. [high] Drawer open/refresh uses live SystemHTMLRenderer (never stale CustomHTML) + preserves dark theme
//  2. [medium] Single in-place DOM patch via #doro-app-root & __dorothySystemApplyUpdate (zero double LoadHTML)
//  3. [medium] Embedded *core.Engine cancel conflict translates *core.ActionExecError -> Conflict + Current hydration
//  4. [medium] Non-head background segment preserves its own Controller/ControlVersion (no branch-head bleed)
//  5. [medium] Completed/updated tasks recompute AvailableActions (never leak stale cancel/report/complete)
//  6. [medium] Sticky steeringInterrupt clears on EventMessageAdded(SpeakerDot) and SyncFromCore(PendingSteers==0)
//  7. [medium] Empty retry preserves card.FailureReason instead of overwriting with "unknown error"
//  8. [medium, security] Strict Kanban Core action allowlist + scoped CallerAppView grant routing
//  9. [low] verify fallback to RefreshExternalTask when PendingOps empty; clean report Evidence separation & JS input clear
func TestP216_MargoIntegrationRegressions(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 22, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		cfg.Theme = "dark"
		yes := true
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() { _ = eng.Close() }()

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-margo-r2",
		RootPath:    filepath.Join(dataDir, "repo-margo"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	task := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-margo-1",
		WorkspaceID: ws.ID,
		BranchRef:   "task/margo-1",
		Title:       "Margo 集成回归验证任务",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	fork := p216ForkTaskSegment(t, eng, ws.ID, "task/margo-1", task.ID, filepath.Join(dataDir, "wt-margo"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), task.ID, model.TaskAttempt{
		SegmentID: fork.Segment.SegmentID,
		BranchRef: fork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt: %v", aErr)
	}

	// 1. [high] Opening & refreshing from desktop drawer (SidebarManager.OpenApp / RefreshApp) MUST render live ViewID/NavEpoch & dark theme!
	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	if desc, ok := st.Sidebar().catalog[KanbanAppID]; !ok || desc.CustomHTML != "" {
		t.Fatalf("built-in system-board catalog entry must not cache CustomHTML: ok=%v len=%d", ok, len(desc.CustomHTML))
	}
	drawerSnap, err := st.Sidebar().OpenApp(KanbanAppID, ViewSnapshotProjection{Theme: "dark"}, true)
	if err != nil {
		t.Fatalf("drawer Sidebar.OpenApp(system-board): %v", err)
	}
	insts := fakeWV.Instances()
	if len(insts) == 0 {
		t.Fatal("expected mounted WebView from drawer open")
	}
	boardInst := insts[len(insts)-1]
	drawerHTML := boardInst.HTML()
	if !strings.Contains(drawerHTML, fmt.Sprintf(`data-view-id="%s"`, drawerSnap.ViewID)) ||
		!strings.Contains(drawerHTML, fmt.Sprintf(`data-nav-epoch="%d"`, drawerSnap.NavEpoch)) ||
		!strings.Contains(drawerHTML, `--doro-canvas: #161317;`) ||
		!strings.Contains(drawerHTML, `background: var(--doro-canvas)`) ||
		!strings.Contains(drawerHTML, `<div id="doro-app-root">`) ||
		!strings.Contains(drawerHTML, `window.__dorothySystemApplyUpdate`) {
		t.Fatalf("drawer open HTML missing live view_id/nav_epoch, dark theme, or in-place update root")
	}
	refSnap, err := st.Sidebar().RefreshApp(KanbanAppID, ViewSnapshotProjection{Theme: "dark"}, true)
	if err != nil {
		t.Fatalf("drawer Sidebar.RefreshApp(system-board): %v", err)
	}
	refHTML := boardInst.HTML()
	if !strings.Contains(refHTML, fmt.Sprintf(`data-nav-epoch="%d"`, refSnap.NavEpoch)) {
		t.Fatalf("drawer refresh HTML carried stale nav_epoch (want %d)", refSnap.NavEpoch)
	}
	// Clicking SelectCard must keep dark theme (#161317), never flipping back to light (#FAF7F4).
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore: %v", err)
	}
	if _, err := st.Kanban().SelectCard(task.ID); err != nil {
		t.Fatalf("SelectCard: %v", err)
	}
	if !strings.Contains(boardInst.HTML(), `--doro-canvas: #161317;`) {
		t.Fatalf("SelectCard flipped dark theme back to light")
	}

	// 2. [medium] State.ApplyEvent pushes ONCE via in-place Eval (__dorothySystemApplyUpdate), zero double LoadHTML!
	var evalCount atomic.Int32
	boardInst.SetEvalHandler(func(script string) (any, error) {
		if strings.Contains(script, "__dorothySystemApplyUpdate") {
			evalCount.Add(1)
			return true, nil
		}
		return false, nil
	})
	liveUpdate := model.ManagedTask{
		ID:        "task-margo-inplace",
		Workspace: ws.ID,
		Title:     "原位更新单次推送验证",
		Status:    "in_progress",
		Version:   1,
		CreatedAt: clk.Now().UTC(),
		UpdatedAt: clk.Now().UTC(),
	}
	st.ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &liveUpdate})
	if got := evalCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 in-place __dorothySystemApplyUpdate eval on EventTaskChanged (no double refresh), got %d", got)
	}
	boardInst.SetEvalHandler(nil)

	// 3. [medium] Embedded *core.Engine cancel conflict translates *core.ActionExecError -> Conflict=true + Current hydration!
	// Advance task version in Core to v3, then cancel via embedded engine gateway with stale expected_version=1.
	repRaw, _ := json.Marshal(model.TaskReportRequest{ProgressNote: "bump version"})
	repResp, uErr := eng.ExecuteAction(ctx, p216Owner(), model.ActionInvokeRequest{
		Action:   model.ActionTaskReport,
		TargetID: task.ID,
		Params:   repRaw,
	})
	if uErr != nil {
		t.Fatalf("ActionTaskReport: %v", uErr)
	}
	updatedTask := repResp.Data.(model.ManagedTask)
	staleV := 1
	cancelOut, cancelErr := st.Kanban().CancelTaskFromKanban(ctx, task.ID, &staleV, "stale cancel")
	if cancelErr == nil || !cancelOut.Conflict || cancelOut.ConflictCode != "version_conflict" {
		t.Fatalf("expected embedded *core.Engine cancel conflict translated to Conflict=true/version_conflict, got out=%+v err=%v", cancelOut, cancelErr)
	}
	hydratedCard, _ := st.Kanban().Card(task.ID)
	if hydratedCard.Version != updatedTask.Version {
		t.Fatalf("expected embedded cancel conflict to hydrate current task v%d, got v%d", updatedTask.Version, hydratedCard.Version)
	}

	// 4. [medium] Non-head background segment must NOT inherit branch-head Controller/TakenOver/ControlVersion!
	nonHeadTask := model.ManagedTask{
		ID:        "task-margo-nonhead",
		Workspace: ws.ID,
		BranchRef: "branch/shared-nonhead",
		SegmentID: "seg-bg-nonhead",
		Title:     "非 Head 后台段控制版本隔离",
		Status:    "in_progress",
		Version:   1,
		CreatedAt: clk.Now().UTC(),
		UpdatedAt: clk.Now().UTC(),
	}
	st.Kanban().ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &nonHeadTask})
	st.Kanban().mu.Lock()
	st.Kanban().applySegmentControlLocked(nonHeadTask.ID, model.SegmentControlResponse{
		Segment: model.SegmentNode{
			SegmentID:      "seg-bg-nonhead",
			Ref:            "branch/shared-nonhead",
			Status:         model.SegmentStatusActive,
			Controller:     "dot",
			TakenOver:      false,
			ControlVersion: 2,
		},
		Branch: model.BranchRefState{
			Ref:            "branch/shared-nonhead",
			HeadSegmentID:  "seg-newer-head", // different from seg-bg-nonhead!
			Controller:     "master:head",
			TakenOver:      true,
			ControlVersion: 10,
		},
	})
	st.Kanban().mu.Unlock()
	nhCard, _ := st.Kanban().Card(nonHeadTask.ID)
	if nhCard.Controller != "dot" || nhCard.TakenOver || nhCard.ControlVersion != 2 {
		t.Fatalf("non-head background segment polluted by branch head state: %+v", nhCard)
	}

	// 5. [medium] Completed task with stale AvailableActions must recompute to ["inspect"] only!
	staleCompleted := model.ManagedTask{
		ID:               "task-margo-completed-stale-actions",
		Workspace:        ws.ID,
		Title:            "已完成任务旧动作清理",
		Status:           "completed",
		Version:          5,
		AvailableActions: []string{"cancel", "report", "complete"}, // stale!
		CreatedAt:        clk.Now().UTC(),
		UpdatedAt:        clk.Now().UTC(),
	}
	st.Kanban().ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &staleCompleted})
	compCard, _ := st.Kanban().Card(staleCompleted.ID)
	if len(compCard.AvailableActions) != 1 || compCard.AvailableActions[0] != "inspect" {
		t.Fatalf("completed task kept stale AvailableActions: %+v", compCard.AvailableActions)
	}

	// 6. [medium] Sticky steeringInterrupt clears on EventMessageAdded(SpeakerDot) (reconciling authoritative Core PendingSteers==0) AND on SyncFromCore(PendingSteers==0)!
	if _, err := st.Kanban().SteerTaskSegment(ctx, task.ID, "转向先修复单测", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment interrupt #1: %v", err)
	}
	cSteer1, _ := st.Kanban().Card(task.ID)
	if cSteer1.DisplayPhase != KanbanPhaseSteeringInterrupt {
		t.Fatalf("expected steering_interrupt, got %+v", cSteer1)
	}
	// Core consumes queued steers before Dot emits its reply.
	if _, _, err := eng.ConsumeSegmentSteers(fork.Segment.SegmentID); err != nil {
		t.Fatalf("ConsumeSegmentSteers before Dot reply: %v", err)
	}
	st.ApplyEvent(model.Event{
		Kind: model.EventMessageAdded,
		Message: &model.HistoryMessage{
			ID:        "msg-dot-steer-ack",
			SegmentID: fork.Segment.SegmentID,
			Speaker:   model.SpeakerDot,
			Text:      "已按新指令转向处理。",
		},
	})
	cSteerClearedByMsg, _ := st.Kanban().Card(task.ID)
	if cSteerClearedByMsg.SteeringInterrupt || cSteerClearedByMsg.DisplayPhase != KanbanPhaseInProgress {
		t.Fatalf("expected EventMessageAdded(SpeakerDot) to clear steering_interrupt -> in_progress via authoritative segment.read, got %+v", cSteerClearedByMsg)
	}
	// Trigger again and verify SyncFromCore with PendingSteers==0 clears it too.
	st.Kanban().mu.Lock()
	st.Kanban().steeringInterrupt[task.ID] = true
	st.Kanban().mu.Unlock()
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore after steer consumed: %v", err)
	}
	cSteerClearedBySync, _ := st.Kanban().Card(task.ID)
	if cSteerClearedBySync.SteeringInterrupt || cSteerClearedBySync.DisplayPhase != KanbanPhaseInProgress {
		t.Fatalf("expected SyncFromCore(PendingSteers==0) to clear steering_interrupt -> in_progress, got %+v", cSteerClearedBySync)
	}

	// 7. [medium] Empty retry preserves card.FailureReason instead of sending empty ErrorText ("unknown error")!
	failedCardTask := eng.RegisterTask(model.ManagedTask{
		ID:            "task-margo-failed-retry",
		Workspace:     ws.ID,
		Title:         "空重试保留失败原因验证",
		Status:        "failed",
		FailureReason: "insufficient_quota",
	})
	capGW := &p216CapturingGateway{inner: &adaptedKanbanGateway{inner: eng}}
	st.Kanban().SetGateway(capGW)
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore failedCardTask: %v", err)
	}
	bLive, _ := st.Sidebar().BindingFor(KanbanAppID)
	if _, err := st.Kanban().HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       bLive.ViewID,
		NavEpoch:     bLive.NavEpoch,
		Origin:       bLive.Origin,
		ChannelToken: bLive.ChannelToken,
		Action:       "retry",
		TaskID:       failedCardTask.ID,
	}); err != nil {
		t.Fatalf("HandleViewCommand(retry empty): %v", err)
	}
	if !strings.Contains(capGW.lastParams(model.ActionTaskRetry), "insufficient_quota") {
		t.Fatalf("empty retry did not preserve FailureReason 'insufficient_quota', params=%s", capGW.lastParams(model.ActionTaskRetry))
	}

	// 8. [medium, security] Strict Kanban action allowlist & scoped CallerAppView grant routing!
	for _, forbidden := range []model.ActionName{model.ActionConfigSet, model.ActionHarnessPolicySet, model.ActionDreamTrigger} {
		if IsKanbanAllowedCoreAction(forbidden) {
			t.Fatalf("action %s must not be in Kanban allowlist", forbidden)
		}
		if _, fErr := (&adaptedKanbanGateway{inner: eng}).InvokeAction(ctx, p216Owner(), model.ActionInvokeRequest{Action: forbidden}); !errors.Is(fErr, ErrViewActionForbidden) {
			t.Fatalf("expected ErrViewActionForbidden for %s on adaptedKanbanGateway, got %v", forbidden, fErr)
		}
	}
	rb, rbErr := NewRemoteBridge(ctx, RemoteBridgeOptions{DataDir: dataDir, Kind: model.ClientKindDesktop})
	if rbErr != nil {
		t.Fatalf("NewRemoteBridge: %v", rbErr)
	}
	defer func() { _ = rb.Close() }()
	rkg := NewRemoteKanbanGateway(rb)
	if _, fErr := rkg.InvokeAction(ctx, p216Owner(), model.ActionInvokeRequest{Action: model.ActionConfigSet}); !errors.Is(fErr, ErrViewActionForbidden) {
		t.Fatalf("expected ErrViewActionForbidden for config.set on RemoteKanbanGateway, got %v", fErr)
	}

	callerRec := &p216CallerRecordingGateway{inner: &adaptedKanbanGateway{inner: eng}}
	st.Kanban().SetGateway(callerRec)
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore with caller recorder: %v", err)
	}
	if got := callerRec.lastCaller(model.ActionTaskList); got.Kind != model.CallerAppView {
		t.Fatalf("expected ActionTaskList routed via scoped CallerAppView grant, got %+v", got)
	}
	tCard, _ := st.Kanban().Card(task.ID)
	if _, err := st.Kanban().TakeoverTaskSegment(ctx, task.ID, tCard.ControlVersion, "master:owner", "owner takeover"); err != nil {
		t.Fatalf("TakeoverTaskSegment: %v", err)
	}
	if got := callerRec.lastCaller(model.ActionSegmentTakeover); got.Kind != model.CallerOwnerClient {
		t.Fatalf("expected owner-only ActionSegmentTakeover routed via CallerOwnerClient, got %+v", got)
	}

	// 9. [low] verify fallback to RefreshExternalTask when PendingOps empty + clean report Evidence + JS input clear / cancel exclusion!
	extOnly := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-margo-ext-verify",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: ws.ID,
		Title:       "外部无 PendingOps 核对降级刷新",
		ExternalRef: &model.ExternalTaskRef{
			Connection:    "ExtVerify",
			RemoteID:      "88",
			SupportsQuery: true,
			RemoteStatus:  "running",
		},
	})
	var extQueried atomic.Int32
	eng.SetExternalTaskClient(&p216ExternalClient{
		onQuery: func(_ context.Context, _ model.ExternalTaskRef) (core.ExternalTaskState, error) {
			extQueried.Add(1)
			return core.ExternalTaskState{RemoteStatus: "running", RemoteSeq: 2, Evidence: "fresh_ext_read"}, nil
		},
	})
	st.Kanban().SetGateway(&p216EngineGateway{eng: eng})
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore extOnly: %v", err)
	}
	if _, err := st.Kanban().HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       bLive.ViewID,
		NavEpoch:     bLive.NavEpoch,
		Origin:       bLive.Origin,
		ChannelToken: bLive.ChannelToken,
		Action:       "verify",
		TaskID:       extOnly.ID,
	}); err != nil {
		t.Fatalf("HandleViewCommand(verify external fallback): %v", err)
	}
	if extQueried.Load() != 1 {
		t.Fatalf("expected verify on external task with no PendingOps to fall back to RefreshExternalTask, queries=%d", extQueried.Load())
	}
	repTask, repErr := st.Kanban().HandleViewCommand(ctx, KanbanViewCommand{
		ViewID:       bLive.ViewID,
		NavEpoch:     bLive.NavEpoch,
		Origin:       bLive.Origin,
		ChannelToken: bLive.ChannelToken,
		Action:       "report",
		TaskID:       task.ID,
		Text:         "仅进度说明",
	})
	if repErr != nil {
		t.Fatalf("HandleViewCommand(report text only): %v", repErr)
	}
	repMT := repTask.(model.ManagedTask)
	if repMT.ProgressNote != "仅进度说明" || repMT.Evidence != "" {
		t.Fatalf("report must set ProgressNote only and leave Evidence empty when Reason is empty: %+v", repMT)
	}
	latestHTML := st.Kanban().RenderHTML(true)
	if !strings.Contains(latestHTML, `liveInput.value = ''`) || !strings.Contains(latestHTML, `textConsumed[action]`) {
		t.Fatalf("Kanban HTML script missing live input clear after submit or textConsumed action gating")
	}
	if !strings.Contains(latestHTML, `newInputs[k].getAttribute('data-kanban-input') === activeTaskId`) {
		t.Fatalf("Kanban HTML script should match activeTaskId by attribute equality without CSS selector escaping")
	}

	// --- Margo Round 3 security & concurrency regressions ---

	// R3-1 [medium, security]: Revoked view binding MUST fail closed with ErrViewChannelRevoked (never fall back to owner!).
	stRevoke := NewState(eng)
	revWV := NewFakeWebViewBackend()
	stRevoke.SetWebViewBackend(revWV)
	defer stRevoke.Shutdown()
	if _, err := stRevoke.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("stRevoke.OpenSideApp: %v", err)
	}
	revInsts := revWV.Instances()
	if len(revInsts) == 0 {
		t.Fatal("missing FakeWebViewInstance on stRevoke")
	}
	revInsts[len(revInsts)-1].SimulateRenderCrash("simulated_crash")
	if _, err := stRevoke.Kanban().SyncFromCore(ctx); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("revoked binding must fail closed on SyncFromCore with ErrViewChannelRevoked, got %v", err)
	}
	if _, err := stRevoke.Kanban().CancelTaskFromKanban(ctx, task.ID, nil, "should fail closed"); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("revoked binding must fail closed on CancelTaskFromKanban with ErrViewChannelRevoked, got %v", err)
	}
	// Recovery via Refresh must still succeed once SidebarManager mints a fresh binding!
	if _, err := stRevoke.Kanban().Refresh(ctx, true); err != nil {
		t.Fatalf("Refresh recovery after crash failed: %v", err)
	}

	// R3-2 [low, security]: EventWorkspaceChanged must NEVER push ChannelToken into Kanban JS via RefreshOpenSystemViews!
	var wsEvalTokenLeaked atomic.Bool
	bLiveNow, _ := st.Sidebar().BindingFor(KanbanAppID)
	boardInst.SetEvalHandler(func(script string) (any, error) {
		if bLiveNow.ChannelToken != "" && strings.Contains(script, bLiveNow.ChannelToken) {
			wsEvalTokenLeaked.Store(true)
		}
		return true, nil
	})
	st.ApplyEvent(model.Event{Kind: model.EventWorkspaceChanged, Workspace: &ws})
	boardInst.SetEvalHandler(nil)
	if wsEvalTokenLeaked.Load() {
		t.Fatal("LEAK: EventWorkspaceChanged pushed ChannelToken into Kanban JS via RefreshOpenSystemViews")
	}

	// R3-3 [medium]: Fresh drawer Sidebar.OpenApp(system-board) automatically triggers SyncFromCore so taken-over segment metadata is live!
	stDrawer := NewState(eng)
	drawerWV := NewFakeWebViewBackend()
	stDrawer.SetWebViewBackend(drawerWV)
	defer stDrawer.Shutdown()
	if _, err := stDrawer.Sidebar().OpenApp(KanbanAppID, ViewSnapshotProjection{Theme: "dark"}, true); err != nil {
		t.Fatalf("stDrawer.Sidebar().OpenApp: %v", err)
	}
	dInsts := drawerWV.Instances()
	if len(dInsts) == 0 || !strings.Contains(dInsts[len(dInsts)-1].HTML(), `data-controller="master:owner"`) {
		t.Fatalf("fresh drawer OpenApp did not sync live segment takeover controller from Core")
	}

	// R3-4 [medium]: External workflow tasks must NOT expose local task.retry and RetryTask must reject them!
	failedExt := eng.RegisterTask(model.ManagedTask{
		ID:            "task-margo-ext-failed",
		Kind:          model.TaskKindExternalWorkflow,
		Workspace:     ws.ID,
		Title:         "外部失败任务禁止本地重试",
		Status:        "failed",
		FailureReason: "remote webhook 500",
		ExternalRef: &model.ExternalTaskRef{
			Connection:    "ExtFail",
			RemoteID:      "500",
			SupportsQuery: true,
			RemoteStatus:  "failed",
		},
	})
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore failedExt: %v", err)
	}
	fExtCard, _ := st.Kanban().Card(failedExt.ID)
	for _, a := range fExtCard.AvailableActions {
		if a == "retry" {
			t.Fatalf("external failed task must not expose local 'retry' action: %+v", fExtCard.AvailableActions)
		}
	}
	if _, err := st.Kanban().RetryTask(ctx, failedExt.ID, model.TaskRetryRequest{}); !errors.Is(err, ErrKanbanActionNotAllowed) {
		t.Fatalf("expected ErrKanbanActionNotAllowed when calling RetryTask on external task, got %v", err)
	}

	// R3-5 [medium]: Concurrent SyncFromCore with pre-steer PendingSteers==0 at equal ControlVersion must NOT clobber newer steer!
	raceTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-margo-steer-race",
		WorkspaceID: ws.ID,
		BranchRef:   "task/margo-steer-race",
		Title:       "并发同步不覆盖打断转向验证",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	raceFork := p216ForkTaskSegment(t, eng, ws.ID, "task/margo-steer-race", raceTask.ID, filepath.Join(dataDir, "wt-race"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), raceTask.ID, model.TaskAttempt{
		SegmentID: raceFork.Segment.SegmentID,
		BranchRef: raceFork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt raceTask: %v", aErr)
	}
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore raceTask: %v", err)
	}
	segListStarted := make(chan struct{}, 1)
	segListRelease := make(chan struct{})
	raceGW := &p216BlockingSegmentListGateway{
		inner:   &p216EngineGateway{eng: eng},
		started: segListStarted,
		release: segListRelease,
		staleSeg: model.SegmentNode{
			SegmentID:      raceFork.Segment.SegmentID,
			Ref:            raceFork.Branch.Ref,
			TaskID:         raceTask.ID,
			WorkspaceID:    ws.ID,
			Status:         model.SegmentStatusActive,
			Controller:     "dot",
			ControlVersion: 1,
			PendingSteers:  0, // pre-steer snapshot!
		},
	}
	st.Kanban().SetGateway(raceGW)
	syncDone := make(chan error, 1)
	go func() {
		_, sErr := st.Kanban().SyncFromCore(ctx)
		syncDone <- sErr
	}()
	<-segListStarted
	// While SyncFromCore is in flight, execute hard --interrupt steer at equal ControlVersion=1!
	if _, err := st.Kanban().SteerTaskSegment(ctx, raceTask.ID, "紧急转向", true, nil); err != nil {
		t.Fatalf("concurrent SteerTaskSegment: %v", err)
	}
	close(segListRelease)
	if sErr := <-syncDone; sErr != nil {
		t.Fatalf("concurrent SyncFromCore: %v", sErr)
	}
	raceCard, _ := st.Kanban().Card(raceTask.ID)
	if !raceCard.SteeringInterrupt || raceCard.PendingSteers == 0 || raceCard.DisplayPhase != KanbanPhaseSteeringInterrupt {
		t.Fatalf("stale concurrent SyncFromCore clobbered newer steer at equal ControlVersion: %+v", raceCard)
	}

	// R3-6 [low]: Stale event rejection updates mounted DOM with stale receipt audit count, and adaptedKanbanGateway unwraps KanbanExternalRefresher!
	staleEvTask := raceTask
	staleEvTask.Version = 0 // older than current card version
	staleEvTask.Status = "pending"
	// Set card version >= 2 first so v1 is strictly stale.
	st.Kanban().mu.Lock()
	rc := st.Kanban().cards[raceTask.ID]
	rc.Version = 3
	st.Kanban().cards[raceTask.ID] = rc
	st.Kanban().mu.Unlock()
	staleEvTask.Version = 1
	st.Kanban().ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &staleEvTask})
	if !strings.Contains(boardInst.HTML(), "已拒绝过期回执：1 条") {
		t.Fatalf("rejected stale event did not refresh mounted DOM with stale receipt counter")
	}
	if _, okRef := extractExternalRefresher(&adaptedKanbanGateway{inner: &p216EngineGateway{eng: eng}}); !okRef {
		t.Fatal("extractExternalRefresher failed to unwrap KanbanExternalRefresher through adaptedKanbanGateway")
	}
}

type p216BlockingSegmentListGateway struct {
	inner    KanbanCoreGateway
	started  chan struct{}
	release  chan struct{}
	staleSeg model.SegmentNode
	once     sync.Once
}

func (g *p216BlockingSegmentListGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	if req.Action == model.ActionSegmentList {
		g.once.Do(func() {
			g.started <- struct{}{}
			<-g.release
		})
		return model.ActionInvokeResponse{
			Data: model.SegmentListResponse{
				Segments: []model.SegmentNode{g.staleSeg},
			},
		}, nil
	}
	return g.inner.InvokeAction(ctx, caller, req)
}

type p216ActionCountingGateway struct {
	inner  KanbanCoreGateway
	mu     sync.Mutex
	counts map[model.ActionName]int
}

func (g *p216ActionCountingGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	g.mu.Lock()
	if g.counts == nil {
		g.counts = make(map[model.ActionName]int)
	}
	g.counts[req.Action]++
	g.mu.Unlock()
	return g.inner.InvokeAction(ctx, caller, req)
}

func (g *p216ActionCountingGateway) count(action model.ActionName) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[action]
}

// Regression suite covering all Codex Review findings on PR #75:
//  1. Desktop composer submission (SubmitComposerDraft & real views.go Send button click via ui.NewTester)
//     freezes the selected Kanban card reference at send time and routes explicit cancellation
//     onto Core's immediate control path bypassing a busy model turn.
//  2. kanban_view.go awaits async RPC Promises (.then/.catch), renders feedback & inspect/segment
//     detail output, and clears input ONLY after resolved success (preserving draft on error).
//  3. applySegmentControlLocked / InspectTaskSegment / SteerTaskSegment never overwrite newer
//     card state from stale/rejected responses or responses whose segment no longer matches ActiveSegmentID.
//  4. SyncFromCore avoids N+1 ActionTaskAttempts RPCs (lazy on-demand loading via InspectTask).
func TestP216_CodexReviewRegressions(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 21, 0, 10, 0, 0, time.UTC))

	// Block the model turn on promptGate so we prove desktop composer cancel bypasses the busy turn!
	promptStarted := make(chan struct{}, 2)
	promptGate := make(chan struct{})
	acp := &p216BlockingACPFactory{
		promptStart: promptStarted,
		promptGate:  promptGate,
	}
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		yes := true
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() {
		close(promptGate)
		_ = eng.Close()
	}()

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-codex-reg",
		RootPath:    filepath.Join(dataDir, "repo-codex"),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	t1 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-codex-1",
		WorkspaceID: ws.ID,
		BranchRef:   "task/codex-1",
		Title:       "桌面发送框冻结引用与直接取消任务 1",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	t2 := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-codex-2",
		WorkspaceID: ws.ID,
		BranchRef:   "task/codex-2",
		Title:       "桌面发送框切换后选中的任务 2",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	t1Fork := p216ForkTaskSegment(t, eng, ws.ID, "task/codex-1", t1.ID, filepath.Join(dataDir, "wt-codex-1"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), t1.ID, model.TaskAttempt{
		SegmentID: t1Fork.Segment.SegmentID,
		BranchRef: t1Fork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt t1: %v", aErr)
	}

	// 4. Verify SyncFromCore avoids N+1 ActionTaskAttempts calls while InspectTask loads attempts lazily!
	st := NewState(eng)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()
	countGW := &p216ActionCountingGateway{inner: &adaptedKanbanGateway{inner: eng}}
	st.SetKanbanGateway(countGW)
	if _, err := st.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("OpenSideApp(system-board): %v", err)
	}
	if got := countGW.count(model.ActionTaskAttempts); got != 0 {
		t.Fatalf("SyncFromCore/Open must not make N+1 ActionTaskAttempts RPCs, got %d", got)
	}
	inspected, err := st.Kanban().InspectTask(ctx, t1.ID)
	if err != nil || len(inspected.Attempts) == 0 {
		t.Fatalf("InspectTask should lazily load attempt history, res=%+v err=%v", inspected, err)
	}
	if got := countGW.count(model.ActionTaskAttempts); got != 1 {
		t.Fatalf("expected 1 on-demand ActionTaskAttempts call from InspectTask, got %d", got)
	}

	// 1a. Desktop composer question path (real views.go Send button click via ui.NewTester):
	// freezes selected card ref & attaches lightweight tag without unrelated dump!
	recBridge := newFakeBridge(eng.Snapshot())
	stQuery := NewState(recBridge)
	stQuery.SetWebViewBackend(NewFakeWebViewBackend())
	stQuery.SetKanbanGateway(&adaptedKanbanGateway{inner: eng})
	defer stQuery.Shutdown()
	if _, err := stQuery.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("stQuery.OpenSideApp: %v", err)
	}
	if _, err := stQuery.Kanban().SelectCard(t1.ID); err != nil {
		t.Fatalf("stQuery SelectCard t1: %v", err)
	}
	stQuery.SetChatDraft("这个任务现在进展如何？")
	ttQuery := ui.NewTester(stQuery.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	ttQuery.Frame()
	if err := ttQuery.Click("发送"); err != nil {
		t.Fatalf("click desktop Send button for Kanban query: %v", err)
	}
	ttQuery.Frame()
	cmds := recBridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage {
		t.Fatalf("expected 1 CmdSendMessage from desktop Send button, got %+v", cmds)
	}
	if !strings.Contains(cmds[0].Text, "task_id="+t1.ID) || !strings.Contains(cmds[0].Text, "这个任务现在进展如何？") {
		t.Fatalf("desktop Send button query did not attach frozen lightweight Kanban ref for %s: %q", t1.ID, cmds[0].Text)
	}
	if strings.Contains(cmds[0].Text, t2.Title) {
		t.Fatalf("desktop Send button query leaked unrelated card payload: %q", cmds[0].Text)
	}
	if m := stQuery.Kanban().Metrics(); m.ReferenceOnlyQueries != 1 || m.TempRefsReleased != 1 {
		t.Fatalf("expected desktop Send button query to record & release 1 reference-only ref, got %+v", m)
	}
	// Codex Round 2 #1: Questions containing cancel prefixes ("取消这个任务会影响什么？" / "cancel this task?")
	// MUST route through normal chat CmdSendMessage with frozen ref, NEVER cancelling the task!
	for _, qText := range []string{"取消这个任务会影响什么？", "cancel this task?"} {
		qCmd, qSent, qErr := stQuery.SubmitComposerDraft(qText)
		if qErr != nil || !qSent || qCmd.Kind != model.CmdSendMessage || !strings.Contains(qCmd.Text, "task_id="+t1.ID) {
			t.Fatalf("question %q must route through normal CmdSendMessage with Kanban ref (not direct cancel), got cmd=%+v sent=%v err=%v", qText, qCmd, qSent, qErr)
		}
		cCheck, _ := stQuery.Kanban().Card(t1.ID)
		if cCheck.Status == "cancelled" {
			t.Fatalf("question %q erroneously cancelled task %s!", qText, t1.ID)
		}
	}

	// 1b. Desktop composer direct cancel path (SubmitComposerDraft & real views.go Send button click)
	// WHILE model turn is actively BLOCKED!
	if _, err := st.Kanban().SelectCard(t1.ID); err != nil {
		t.Fatalf("SelectCard t1: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "阻塞中的长对话轮次"}); err != nil {
		t.Fatalf("queue blocking chat turn: %v", err)
	}
	select {
	case <-promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocked model turn")
	}
	wakesBefore := acp.prompts.Load()

	// Cancel t1 via desktop SubmitComposerDraft while model turn is actively blocked -> immediate control path, 0 wakes!
	cancelDone := make(chan error, 1)
	go func() {
		cmd, handled, cErr := st.SubmitComposerDraft("取消这个任务")
		if !handled {
			cancelDone <- errors.New("desktop SubmitComposerDraft did not handle direct cancel")
			return
		}
		if cmd.Kind == model.CmdSendMessage {
			cancelDone <- errors.New("desktop cancel erroneously queued CmdSendMessage behind busy model turn")
			return
		}
		cancelDone <- cErr
	}()
	select {
	case cErr := <-cancelDone:
		if cErr != nil {
			t.Fatalf("desktop direct cancel failed: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("desktop direct cancel blocked on busy model turn!")
	}
	if acp.prompts.Load() != wakesBefore {
		t.Fatalf("desktop direct cancel woke model: before=%d after=%d", wakesBefore, acp.prompts.Load())
	}
	c1After, _ := st.Kanban().Card(t1.ID)
	if c1After.Status != "cancelled" {
		t.Fatalf("expected t1 cancelled via desktop SubmitComposerDraft, got %+v", c1After)
	}

	// Cancel t2 via REAL desktop views.go Send button click while model turn is STILL blocked!
	if _, err := st.Kanban().SelectCard(t2.ID); err != nil {
		t.Fatalf("SelectCard t2: %v", err)
	}
	st.SetChatDraft("cancel this task")
	ttCancel := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	ttCancel.Frame()
	if err := ttCancel.Click("发送"); err != nil {
		if err2 := ttCancel.Click("排队发送"); err2 != nil {
			t.Fatalf("click desktop Send button for direct cancel: %v / %v", err, err2)
		}
	}
	ttCancel.Frame()
	p216WaitUntil(t, 2*time.Second, func() bool {
		c2, ok := st.Kanban().Card(t2.ID)
		return ok && c2.Status == "cancelled"
	}, "desktop Send button direct cancel of t2 while model turn is blocked")
	if acp.prompts.Load() != wakesBefore {
		t.Fatalf("desktop Send button direct cancel woke model: before=%d after=%d", wakesBefore, acp.prompts.Load())
	}

	// 2. Verify kanban_view.go async Promise handling, feedback/detail elements, live DOM re-query + inFlight lock across re-renders!
	htmlDoc := st.Kanban().RenderHTML(false)
	for _, want := range []string{
		`id="kb-feedback"`,
		`id="kb-detail"`,
		`var inFlight = {};`,
		`applyInFlightButtons(root);`,
		`findCardInput(root, taskId)`,
		`(liveInput.value || '').trim() === text`,
		`Promise.resolve(window.__dorothyKanbanDispatch(payload)).then(`,
		`).catch(function(err)`,
		`formatDetail(action, data)`,
		`parsed && parsed.ok === false`,
	} {
		if !strings.Contains(htmlDoc, want) {
			t.Fatalf("kanban_view HTML missing async feedback/in-flight/live-input marker %q", want)
		}
	}
	thenIdx := strings.Index(htmlDoc, `Promise.resolve(window.__dorothyKanbanDispatch(payload)).then(`)
	okFalseIdx := strings.Index(htmlDoc, `parsed && parsed.ok === false`)
	clearIdx := strings.Index(htmlDoc, `liveInput.value = '';`)
	if thenIdx < 0 || okFalseIdx < thenIdx || clearIdx < okFalseIdx {
		t.Fatalf("liveInput.value must only be cleared inside resolved .then() AFTER parsed.ok===false check (then=%d okFalse=%d clear=%d)", thenIdx, okFalseIdx, clearIdx)
	}

	// 3. Stale/rejected segment-control response & moved ActiveSegmentID MUST NOT overwrite newer card state!
	segTask := model.ManagedTask{
		ID:        "task-codex-seg-stale",
		Workspace: ws.ID,
		BranchRef: "task/codex-seg-stale",
		SegmentID: "seg-codex-v1",
		Title:     "过期段响应不覆盖新状态验证",
		Status:    "in_progress",
		Version:   2,
		CreatedAt: clk.Now().UTC(),
		UpdatedAt: clk.Now().UTC(),
	}
	st.Kanban().ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &segTask})
	st.Kanban().ApplyEvent(model.Event{
		Kind: model.EventSegmentControlChanged,
		Segment: &model.SegmentNode{
			SegmentID:      "seg-codex-v1",
			Ref:            "task/codex-seg-stale",
			TaskID:         segTask.ID,
			WorkspaceID:    ws.ID,
			Status:         model.SegmentStatusActive,
			Controller:     "master:owner",
			TakenOver:      true,
			ControlVersion: 5,
		},
	})
	st.Kanban().mu.Lock()
	st.Kanban().applySegmentControlLocked(segTask.ID, model.SegmentControlResponse{
		Segment: model.SegmentNode{
			SegmentID:      "seg-codex-v1",
			Ref:            "task/codex-seg-stale",
			Status:         model.SegmentStatusPaused,
			Controller:     "dot",
			TakenOver:      false,
			ControlVersion: 2, // strictly older than v5!
		},
		Branch: model.BranchRefState{
			Ref:            "task/codex-seg-stale",
			HeadSegmentID:  "seg-codex-v1",
			Controller:     "dot",
			TakenOver:      false,
			ControlVersion: 2,
		},
	})
	st.Kanban().mu.Unlock()
	scAfterStale, _ := st.Kanban().Card(segTask.ID)
	if !scAfterStale.TakenOver || scAfterStale.Controller != "master:owner" || scAfterStale.ControlVersion != 5 || scAfterStale.SegmentStatus != model.SegmentStatusActive {
		t.Fatalf("stale segment-control response overwrote newer v5 card state: %+v", scAfterStale)
	}

	movedTask := segTask
	movedTask.SegmentID = "seg-codex-v2"
	movedTask.Version = 3
	st.Kanban().ApplyEvent(model.Event{Kind: model.EventTaskChanged, Task: &movedTask})
	st.Kanban().mu.Lock()
	st.Kanban().applySegmentControlLocked(segTask.ID, model.SegmentControlResponse{
		Segment: model.SegmentNode{
			SegmentID:      "seg-codex-v1", // OLD segment!
			Ref:            "task/codex-seg-stale",
			Status:         model.SegmentStatusCancelled,
			Controller:     "old-controller",
			TakenOver:      true,
			ControlVersion: 99,
		},
	})
	st.Kanban().mu.Unlock()
	scAfterMoved, _ := st.Kanban().Card(segTask.ID)
	if scAfterMoved.ActiveSegmentID != "seg-codex-v2" || scAfterMoved.Controller == "old-controller" || scAfterMoved.SegmentStatus == model.SegmentStatusCancelled {
		t.Fatalf("late response for old segment polluted card after ActiveSegmentID moved: %+v", scAfterMoved)
	}

	// 5. Gemini App Round 4 #1: renderFromBootstrap must NOT repeatedly loop syncs for a missing/historical segment
	// within the same NavEpoch, and must record sync errors without re-syncing every render.
	missingSegTask := eng.RegisterTask(model.ManagedTask{
		ID:        "task-gemini-missing-seg",
		Workspace: ws.ID,
		SegmentID: "seg-deleted-historical-999",
		Title:     "历史已删除段不重复同步验证",
		Status:    "in_progress",
	})
	stMissing := NewState(eng)
	stMissing.SetWebViewBackend(NewFakeWebViewBackend())
	defer stMissing.Shutdown()
	missingCountGW := &p216ActionCountingGateway{inner: &adaptedKanbanGateway{inner: eng}}
	stMissing.SetKanbanGateway(missingCountGW)
	boot1 := &SystemViewBootstrap{
		AppID:    KanbanAppID,
		ViewID:   "v-missing-1",
		NavEpoch: 1,
		Origin:   KanbanAppOrigin,
	}
	_ = stMissing.Kanban().renderFromBootstrap(boot1, false)
	listCallsAfterFirst := missingCountGW.count(model.ActionTaskList)
	if listCallsAfterFirst != 1 {
		t.Fatalf("expected 1 initial bootstrap sync, got %d", listCallsAfterFirst)
	}
	// Second & third renders at the same NavEpoch must NOT re-sync even though seg-deleted-historical-999 is missing!
	_ = stMissing.Kanban().renderFromBootstrap(boot1, false)
	_ = stMissing.Kanban().renderFromBootstrap(boot1, false)
	if got := missingCountGW.count(model.ActionTaskList); got != 1 {
		t.Fatalf("renderFromBootstrap looped sync for checked missing segment %s: task.list calls=%d (want 1)", missingSegTask.SegmentID, got)
	}
	// Error path: transient failure records LastSyncError() and does not re-loop at the same epoch.
	errCountGW := &p216ErrorCountingGateway{err: errors.New("ipc_temp_down")}
	stMissing.SetKanbanGateway(errCountGW)
	boot2 := &SystemViewBootstrap{
		AppID:    KanbanAppID,
		ViewID:   "v-missing-1",
		NavEpoch: 2,
		Origin:   KanbanAppOrigin,
	}
	_ = stMissing.Kanban().renderFromBootstrap(boot2, false)
	_ = stMissing.Kanban().renderFromBootstrap(boot2, false)
	if errCountGW.calls.Load() != 1 || !strings.Contains(stMissing.Kanban().LastSyncError(), "ipc_temp_down") {
		t.Fatalf("expected 1 failed bootstrap attempt recording LastSyncError without looping, calls=%d err=%q", errCountGW.calls.Load(), stMissing.Kanban().LastSyncError())
	}

	// 6. Codex Round 2 #3 & Gemini Round 4 #2: EventMessageAdded(SpeakerDot) reconciles authoritative Core
	// segment.read PendingSteers (never guessing -1 per reply):
	//   - Case A: Core consumes TWO queued steers in ONE turn -> single Dot reply clears steeringInterrupt!
	//   - Case B: New steer queued mid-turn -> Dot reply sees Core PendingSteers==1 -> KEEPS steeringInterrupt!
	//   - Case C: Stale equal-version SteerTaskSegment response raced by newer event does NOT overwrite newer PendingSteers!
	realSteerTask := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-codex-real-steer",
		WorkspaceID: ws.ID,
		BranchRef:   "task/codex-real-steer",
		Title:       "Core 权威转向队列同步验证",
		Harness:     model.HarnessClaude,
		Model:       "claude-sonnet",
	})
	realSteerFork := p216ForkTaskSegment(t, eng, ws.ID, "task/codex-real-steer", realSteerTask.ID, filepath.Join(dataDir, "wt-real-steer"), model.HarnessClaude, "claude-sonnet")
	if _, _, aErr := eng.StartTaskAttempt(p216Owner(), realSteerTask.ID, model.TaskAttempt{
		SegmentID: realSteerFork.Segment.SegmentID,
		BranchRef: realSteerFork.Branch.Ref,
		Harness:   model.HarnessClaude,
		Model:     "claude-sonnet",
	}, nil); aErr != nil {
		t.Fatalf("StartTaskAttempt realSteerTask: %v", aErr)
	}
	if _, err := st.Kanban().SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore realSteerTask: %v", err)
	}
	// Queue TWO steers in Core -> PendingSteers == 2.
	if _, err := st.Kanban().SteerTaskSegment(ctx, realSteerTask.ID, "转向 1", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment #1: %v", err)
	}
	if _, err := st.Kanban().SteerTaskSegment(ctx, realSteerTask.ID, "转向 2", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment #2: %v", err)
	}
	// Case A: Core consumes BOTH steers in 1 turn -> PendingSteers becomes 0 -> single Dot reply clears steeringInterrupt!
	if _, _, err := eng.ConsumeSegmentSteers(realSteerFork.Segment.SegmentID); err != nil {
		t.Fatalf("ConsumeSegmentSteers batch: %v", err)
	}
	st.Kanban().ApplyEvent(model.Event{
		Kind: model.EventMessageAdded,
		Message: &model.HistoryMessage{
			ID:        "msg-dot-batch-1",
			SegmentID: realSteerFork.Segment.SegmentID,
			Speaker:   model.SpeakerDot,
			Text:      "一轮内已合并处理全部 2 条转向。",
		},
	})
	msBatch, _ := st.Kanban().Card(realSteerTask.ID)
	if msBatch.SteeringInterrupt || msBatch.DisplayPhase != KanbanPhaseInProgress || msBatch.PendingSteers != 0 {
		t.Fatalf("single Dot reply after Core consumed both steers must clear steeringInterrupt via segment.read: %+v", msBatch)
	}
	// Case B: Queue steer #3, then mid-turn steer #4 arrives AFTER consume -> Core PendingSteers == 1 -> Dot reply MUST KEEP steeringInterrupt!
	if _, err := st.Kanban().SteerTaskSegment(ctx, realSteerTask.ID, "转向 3", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment #3: %v", err)
	}
	if _, _, err := eng.ConsumeSegmentSteers(realSteerFork.Segment.SegmentID); err != nil {
		t.Fatalf("ConsumeSegmentSteers #3: %v", err)
	}
	if _, err := st.Kanban().SteerTaskSegment(ctx, realSteerTask.ID, "轮中追加转向 4", true, nil); err != nil {
		t.Fatalf("SteerTaskSegment #4 mid-turn: %v", err)
	}
	st.Kanban().ApplyEvent(model.Event{
		Kind: model.EventMessageAdded,
		Message: &model.HistoryMessage{
			ID:        "msg-dot-midturn-1",
			SegmentID: realSteerFork.Segment.SegmentID,
			Speaker:   model.SpeakerDot,
			Text:      "已处理转向 3，转向 4 仍在队列中。",
		},
	})
	msMid, _ := st.Kanban().Card(realSteerTask.ID)
	if !msMid.SteeringInterrupt || msMid.DisplayPhase != KanbanPhaseSteeringInterrupt || msMid.PendingSteers != 1 {
		t.Fatalf("Dot reply while mid-turn steer remains queued in Core must KEEP steeringInterrupt (PendingSteers=1), got %+v", msMid)
	}
	// Case C: Stale SteerTaskSegment response raced by newer consume event at equal ControlVersion must NOT clobber PendingSteers==0!
	steerRespStarted := make(chan struct{}, 1)
	steerRespRelease := make(chan struct{})
	st.SetKanbanGateway(&p216BlockingSteerGateway{
		inner:   &adaptedKanbanGateway{inner: eng},
		started: steerRespStarted,
		release: steerRespRelease,
	})
	steerErrCh := make(chan error, 1)
	go func() {
		_, sErr := st.Kanban().SteerTaskSegment(ctx, realSteerTask.ID, "并发过期转向响应", true, nil)
		steerErrCh <- sErr
	}()
	<-steerRespStarted
	// While SteerTaskSegment response is returning, a newer EventSegmentChanged reports PendingSteers==0 at equal ControlVersion!
	st.Kanban().ApplyEvent(model.Event{
		Kind: model.EventSegmentChanged,
		Segment: &model.SegmentNode{
			SegmentID:      realSteerFork.Segment.SegmentID,
			Ref:            realSteerFork.Branch.Ref,
			TaskID:         realSteerTask.ID,
			WorkspaceID:    ws.ID,
			Status:         model.SegmentStatusActive,
			ControlVersion: 1,
			PendingSteers:  0,
		},
	})
	close(steerRespRelease)
	if sErr := <-steerErrCh; sErr != nil {
		t.Fatalf("raced SteerTaskSegment returned err: %v", sErr)
	}
	msRaced, _ := st.Kanban().Card(realSteerTask.ID)
	if msRaced.PendingSteers != 0 || msRaced.SteeringInterrupt {
		t.Fatalf("stale raced SteerTaskSegment response clobbered newer PendingSteers==0 at equal ControlVersion: %+v", msRaced)
	}
	st.SetKanbanGateway(&adaptedKanbanGateway{inner: eng})

	// 7. Bonus: embedded *core.Engine (via NewState(eng) -> adaptedKanbanGateway) adapts Engine.RefreshExternalTask directly!
	extEmbedded := p216CreateTask(t, eng, model.TaskCreateRequest{
		ID:          "task-gemini-ext-embedded",
		Kind:        model.TaskKindExternalWorkflow,
		WorkspaceID: ws.ID,
		Title:       "嵌入式 Engine 外部任务直接刷新验证",
		ExternalRef: &model.ExternalTaskRef{
			Connection:    "ExtEmb",
			RemoteID:      "777",
			SupportsQuery: true,
			RemoteStatus:  "running",
		},
	})
	var embExtQueries atomic.Int32
	eng.SetExternalTaskClient(&p216ExternalClient{
		onQuery: func(_ context.Context, ref model.ExternalTaskRef) (core.ExternalTaskState, error) {
			if ref.Connection == "ExtEmb" {
				embExtQueries.Add(1)
				return core.ExternalTaskState{RemoteStatus: "running", RemoteSeq: 3, Evidence: "embedded_refresh_ok"}, nil
			}
			return core.ExternalTaskState{RemoteStatus: "running", RemoteSeq: 1}, nil
		},
	})
	stEmb := NewState(eng)
	stEmb.SetWebViewBackend(NewFakeWebViewBackend())
	defer stEmb.Shutdown()
	if _, err := stEmb.OpenSideApp(KanbanAppID); err != nil {
		t.Fatalf("stEmb.OpenSideApp: %v", err)
	}
	refreshedEmb, err := stEmb.Kanban().RefreshExternalTask(ctx, extEmbedded.ID)
	if err != nil {
		t.Fatalf("embedded NewState(eng) RefreshExternalTask failed: %v", err)
	}
	if embExtQueries.Load() != 1 || refreshedEmb.Evidence != "embedded_refresh_ok" {
		t.Fatalf("expected embedded Engine.RefreshExternalTask invoked via adapter, queries=%d card=%+v", embExtQueries.Load(), refreshedEmb)
	}
}

type p216ErrorCountingGateway struct {
	calls atomic.Int32
	err   error
}

func (g *p216ErrorCountingGateway) InvokeAction(_ context.Context, _ model.CallerIdentity, _ model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	g.calls.Add(1)
	return model.ActionInvokeResponse{}, g.err
}

type p216BlockingSteerGateway struct {
	inner   KanbanCoreGateway
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *p216BlockingSteerGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	resp, err := g.inner.InvokeAction(ctx, caller, req)
	if req.Action == model.ActionSegmentSteer && err == nil {
		g.once.Do(func() {
			g.started <- struct{}{}
			<-g.release
		})
	}
	return resp, err
}

// TestP216_P25AndP27_SystemBoardAttrActionGroupingSingleWorkcopyAndCopyPolish verifies:
//   - body carries data-system-app="system-board" (matching system-settings/memory/schedule)
//   - workspace path and segment ID appear once per card (no duplicate path across meta + workcopy-bar)
//   - primary everyday actions stay directly visible while advanced fork controls collapse into <details class="more-actions"><summary>更多控制</summary>
//   - all 11 DOM data-kanban-action hooks remain present and clickable
//   - Kanban header/subtitle uses natural Chinese copy without internal engineering jargon
func TestP216_P25AndP27_SystemBoardAttrActionGroupingSingleWorkcopyAndCopyPolish(t *testing.T) {
	worktree := `H:\Worktrees\task-live-e2e`
	segID := "seg-live-01"
	cards := []KanbanCard{
		{
			TaskID:           "task-live-1",
			Title:            "修复登录表单校验",
			DisplayPhase:     KanbanPhaseInProgress,
			StatusLabelZH:    "进行中",
			Version:          2,
			Controller:       "dot",
			ControlVersion:   1,
			ActiveSegmentID:  segID,
			Harness:          model.HarnessClaude,
			Model:            "claude-sonnet",
			WorktreePath:     worktree,
			AttemptCount:     1,
			AvailableActions: []string{"cancel", "report", "takeover", "complete"},
			SegmentActions:   []string{"view_segment", "takeover_segment", "steer_soft", "steer_interrupt", "pause_segment"},
		},
	}

	doc := RenderKanbanDocument(cards, "", "", "view-kb-p25", 3, KanbanAppOrigin, false)

	// 1. data-system-app="system-board" on <body>.
	if !strings.Contains(doc, `<body data-system-app="system-board"`) {
		t.Fatalf("Kanban HTML <body> missing data-system-app=\"system-board\"")
	}

	// 2. Single workspace path & single segment ID per card (no duplicate path line).
	if got := strings.Count(doc, worktree); got != 1 {
		t.Fatalf("expected workspace path %q to appear exactly once in card HTML, got %d", worktree, got)
	}
	if got := strings.Count(doc, segID); got != 1 {
		t.Fatalf("expected segment ID %q to appear exactly once in card HTML, got %d", segID, got)
	}
	if strings.Contains(doc, "副本: "+worktree) {
		t.Fatalf("card .meta must not duplicate workspace path already rendered in workcopy-bar")
	}

	// 3. Primary actions directly visible; secondary/fork controls inside <details class="more-actions"><summary>更多控制</summary>.
	actionsIdx := strings.Index(doc, `<div class="actions">`)
	detailsStart := strings.Index(doc, `<details class="more-actions" data-more-actions="task-live-1"><summary>更多控制</summary>`)
	detailsEnd := strings.Index(doc, `</details>`)
	if actionsIdx < 0 || detailsStart < 0 || detailsEnd < detailsStart {
		t.Fatalf("expected both primary .actions block and <details class=\"more-actions\"><summary>更多控制</summary> block")
	}
	primarySection := doc[actionsIdx:detailsStart]
	secondarySection := doc[detailsStart:detailsEnd]

	for _, primaryAct := range []string{"open_deliverables", "report", "complete", "cancel"} {
		marker := fmt.Sprintf(`data-kanban-action="%s"`, primaryAct)
		if !strings.Contains(primarySection, marker) {
			t.Fatalf("expected primary action %q directly visible in .actions section", primaryAct)
		}
		if strings.Contains(secondarySection, marker) {
			t.Fatalf("primary action %q must not be duplicated inside .more-actions", primaryAct)
		}
	}
	for _, secondaryAct := range []string{"takeover", "view_segment", "takeover_segment", "steer_soft", "steer_interrupt", "pause_segment", "select"} {
		marker := fmt.Sprintf(`data-kanban-action="%s"`, secondaryAct)
		if !strings.Contains(secondarySection, marker) {
			t.Fatalf("expected secondary action %q inside <details class=\"more-actions\">", secondaryAct)
		}
		if strings.Contains(primarySection, marker) {
			t.Fatalf("secondary action %q must not clutter primary .actions row", secondaryAct)
		}
	}

	// 4. P2-7 copy polish: natural Chinese without internal engineering jargon.
	for _, jargon := range []string{"单一任务真相源投影", "按稳定 TaskID 锚定", "控制流转中", "已结案"} {
		if strings.Contains(doc, jargon) {
			t.Fatalf("Kanban HTML should not expose internal engineering jargon %q", jargon)
		}
	}
	for _, natural := range []string{"<h1>任务看板</h1>", "共 1 项任务"} {
		if !strings.Contains(doc, natural) {
			t.Fatalf("Kanban HTML missing natural header copy %q", natural)
		}
	}

	// 5. Card without WorktreePath still displays its ActiveSegmentID once in .meta.
	noWorkcopyDoc := RenderKanbanDocument([]KanbanCard{{
		TaskID:          "task-no-wt",
		Title:           "纯对话分叉任务",
		DisplayPhase:    KanbanPhaseInProgress,
		StatusLabelZH:   "进行中",
		Version:         1,
		ActiveSegmentID: "seg-only-meta",
	}}, "", "", "view-kb-p25", 3, KanbanAppOrigin, true)
	if got := strings.Count(noWorkcopyDoc, "seg-only-meta"); got != 1 {
		t.Fatalf("expected segment ID without worktree to appear once in .meta, got %d", got)
	}
}
