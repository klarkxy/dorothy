package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bbolterrors "go.etcd.io/bbolt/errors"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// p405SimACPFactory is a deterministic simulated ACP runner factory for P4-05
// development-phase daily-use acceptance (D158: simulated harness, never real
// ACP login or live model inference).
type p405SimACPFactory struct {
	mu          sync.Mutex
	startCount  atomic.Int32
	promptCount atomic.Int32
	sessionSeq  atomic.Int32
	prompts     []string
	onPrompt    func(ctx context.Context, harness model.HarnessKind, sessionID, text string, emit func(model.TurnEvent)) (string, error)
}

func (f *p405SimACPFactory) New() acpclient.SessionRunner {
	return &p405SimACPRunner{factory: f}
}

type p405SimACPRunner struct {
	factory *p405SimACPFactory
	mu      sync.Mutex
	alive   bool
	harness model.HarnessKind
	modelID string
}

func (r *p405SimACPRunner) Start(_ context.Context, opts acpclient.StartOptions) error {
	r.factory.startCount.Add(1)
	r.mu.Lock()
	r.alive = true
	r.harness = opts.Config.Kind
	r.modelID = opts.Config.Model
	r.mu.Unlock()
	return nil
}

func (r *p405SimACPRunner) NewSession(_ context.Context, _, modelID, _ string) (string, error) {
	r.mu.Lock()
	if modelID != "" {
		r.modelID = modelID
	}
	h := r.harness
	r.mu.Unlock()
	return fmt.Sprintf("acp-p405-%s-%d", h, r.factory.sessionSeq.Add(1)), nil
}

func (r *p405SimACPRunner) RestoreSession(_ context.Context, sessionID, _, modelID, _ string) (string, error) {
	r.mu.Lock()
	if modelID != "" {
		r.modelID = modelID
	}
	r.mu.Unlock()
	if sessionID != "" {
		return sessionID, nil
	}
	return r.NewSession(context.Background(), "", modelID, "")
}

func (r *p405SimACPRunner) Prompt(ctx context.Context, sessionID, text string, emit func(model.TurnEvent)) (string, error) {
	r.factory.promptCount.Add(1)
	r.mu.Lock()
	h := r.harness
	r.mu.Unlock()

	r.factory.mu.Lock()
	r.factory.prompts = append(r.factory.prompts, text)
	fn := r.factory.onPrompt
	r.factory.mu.Unlock()

	if fn != nil {
		return fn(ctx, h, sessionID, text, emit)
	}
	reply := fmt.Sprintf("已由模拟底座 %s 收到并处理。", h)
	if emit != nil {
		emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
		emit(model.TurnEvent{Type: model.TurnEventTurnDone})
	}
	return reply, nil
}

func (r *p405SimACPRunner) Cancel(context.Context, string) error { return nil }
func (r *p405SimACPRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{CanResume: true}
}
func (r *p405SimACPRunner) Alive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alive
}
func (r *p405SimACPRunner) Close() error {
	r.mu.Lock()
	r.alive = false
	r.mu.Unlock()
	return nil
}

func p405HTTPDo(t *testing.T, addr, token, method, path string, headers map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, addr+path, reqBody)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp, raw
}

func p405WaitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func p405NewOwnerToken(t *testing.T) string {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(raw[:])
}

// TestP405_V405_EmptyDirFirstBootSingleCoreModelFreeRemindersAndSettingsRepair
// verifies the P4-05 / V4-05 first-boot and model-free local daily-use gate:
//   - Empty data directory initializes Core without P1 migration or any model.
//   - Standalone CLI Core holds exclusive bbolt ownership; a competing StartLocal
//     fails with bbolt/errors.ErrTimeout and never overwrites ipc.json.
//   - CLI and Desktop clients attach to the exact same single Core instance.
//   - Model-free reminder creation, idempotent owner messaging, history readback,
//     and offline settings repair + rollback work with zero model calls.
//   - Detaching all clients leaves Core running with zero dropped state; clean
//     stop & same-dir restart preserves everything with zero duplicates.
func TestP405_V405_EmptyDirFirstBootSingleCoreModelFreeRemindersAndSettingsRepair(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	ownerToken := p405NewOwnerToken(t)

	// 1. Empty-dir first boot in standalone mode (matches `dorothy serve`).
	eng1, cfg1, err := StartLocal(ctx, LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: ownerToken,
	})
	if err != nil {
		t.Fatalf("StartLocal standalone first boot: %v", err)
	}
	eng1Closed := false
	t.Cleanup(func() {
		if !eng1Closed {
			_ = eng1.Close()
		}
	})

	if cfg1.DataDir != dataDir {
		t.Fatalf("expected DataDir=%q, got %q", dataDir, cfg1.DataDir)
	}
	for _, rel := range []string{"dorothy.db", "config.json", "ipc.json"} {
		if _, err := os.Stat(filepath.Join(dataDir, rel)); err != nil {
			t.Fatalf("expected %s to exist after empty-dir first boot: %v", rel, err)
		}
	}

	// Owner token must NEVER appear inside ipc.json discovery file.
	ipcBytesBefore, err := os.ReadFile(filepath.Join(dataDir, "ipc.json"))
	if err != nil {
		t.Fatalf("read ipc.json: %v", err)
	}
	if strings.Contains(string(ipcBytesBefore), ownerToken) {
		t.Fatal("security violation: standalone ownerToken leaked into ipc.json")
	}

	// 2. Single-Core lock: competing StartLocal MUST fail with bbolt/errors.ErrTimeout and leave ipc.json untouched.
	if _, _, dupErr := StartLocal(ctx, LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: p405NewOwnerToken(t),
	}); !errors.Is(dupErr, bbolterrors.ErrTimeout) {
		t.Fatalf("expected bbolt/errors.ErrTimeout on duplicate StartLocal, got %v", dupErr)
	}
	ipcBytesAfter, err := os.ReadFile(filepath.Join(dataDir, "ipc.json"))
	if err != nil {
		t.Fatalf("re-read ipc.json: %v", err)
	}
	if !bytes.Equal(ipcBytesBefore, ipcBytesAfter) {
		t.Fatal("competing StartLocal modified ipc.json")
	}

	ipc1 := eng1.IPCInfo()
	firstInstanceID := eng1.InstanceID()

	// 3. CLI and Desktop clients attach to the exact same single Core instance.
	cliAttachResp, cliAttachRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/clients/attach", nil, model.ClientAttachRequest{
		ClientID: "cli-p405-primary",
		Kind:     model.ClientKindCLI,
	})
	if cliAttachResp.StatusCode != http.StatusOK || !strings.Contains(string(cliAttachRaw), firstInstanceID) {
		t.Fatalf("CLI attach failed: %d %s", cliAttachResp.StatusCode, string(cliAttachRaw))
	}
	deskAttachResp, deskAttachRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/clients/attach", nil, model.ClientAttachRequest{
		ClientID: "desktop-p405-primary",
		Kind:     model.ClientKindDesktop,
	})
	if deskAttachResp.StatusCode != http.StatusOK || !strings.Contains(string(deskAttachRaw), firstInstanceID) {
		t.Fatalf("Desktop attach failed: %d %s", deskAttachResp.StatusCode, string(deskAttachRaw))
	}

	clientsResp, clientsRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/clients", nil, nil)
	if clientsResp.StatusCode != http.StatusOK ||
		!strings.Contains(string(clientsRaw), "cli-p405-primary") ||
		!strings.Contains(string(clientsRaw), "desktop-p405-primary") {
		t.Fatalf("expected both CLI and Desktop attached to single Core: %d %s", clientsResp.StatusCode, string(clientsRaw))
	}

	// 4. Model-free owner message with idempotent retry (zero duplicate writes) + reminder creation.
	msgHeaders := map[string]string{
		"X-Dorothy-Client-ID":  "cli-p405-primary",
		"X-Dorothy-Request-ID": "req-p405-note-1",
	}
	for attempt := 1; attempt <= 2; attempt++ {
		mResp, mRaw := p405HTTPDo(t, ipc1.Addr, ownerToken, http.MethodPost, "/v1/local/messages", msgHeaders, map[string]string{
			"text": "P4-05 首启无模型留言：今晚记得核对构建说明",
		})
		if mResp.StatusCode != http.StatusAccepted {
			t.Fatalf("attempt %d /v1/local/messages failed: %d %s", attempt, mResp.StatusCode, string(mRaw))
		}
	}

	// Unauthenticated / wrong-token call to /v1/local/stop MUST be rejected (zero privilege escalation).
	unauthResp, _ := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/local/stop", nil, nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when calling /v1/local/stop with non-owner IPC token, got %d", unauthResp.StatusCode)
	}

	// Create deterministic model-free reminder.
	remResp, remRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/reminders", map[string]string{
		"X-Dorothy-Client-ID":  "cli-p405-primary",
		"X-Dorothy-Request-ID": "req-p405-rem-1",
	}, model.ReminderAddRequest{
		Text: "P4-05 无模型日常提醒",
		When: "+3h",
	})
	if remResp.StatusCode != http.StatusCreated {
		t.Fatalf("create model-free reminder: %d %s", remResp.StatusCode, string(remRaw))
	}
	// Duplicate reminder with same RequestID must be deduplicated cleanly.
	remDupResp, _ := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/reminders", map[string]string{
		"X-Dorothy-Client-ID":  "cli-p405-primary",
		"X-Dorothy-Request-ID": "req-p405-rem-1",
	}, model.ReminderAddRequest{
		Text: "P4-05 无模型日常提醒",
		When: "+3h",
	})
	if remDupResp.StatusCode != http.StatusCreated && remDupResp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent reminder retry unexpected status: %d", remDupResp.StatusCode)
	}

	// 5. Offline settings repair & rollback (model-free):
	//    v1: repaired baseline (light, 15) -> v2: temporary change (dark, 18) ->
	//    invalid patch rejected without corruption -> rollback to v1 (light, 15).
	ownerCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "desktop-p405-primary"}
	lightTheme := "light"
	repairedFont := 15
	v1Resp, v1Err := eng1.ExecuteAction(ctx, ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: p405MarshalRaw(t, model.ConfigSetRequest{
			Theme:    &lightTheme,
			FontSize: &repairedFont,
		}),
	})
	if v1Err != nil || !v1Resp.Changed {
		t.Fatalf("offline config.set v1 failed: resp=%+v err=%v", v1Resp, v1Err)
	}
	v1Version := eng1.ConfigVersion()

	darkTheme := "dark"
	fontSize := 18
	setResp, setErr := eng1.ExecuteAction(ctx, ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: p405MarshalRaw(t, model.ConfigSetRequest{
			Theme:    &darkTheme,
			FontSize: &fontSize,
		}),
	})
	if setErr != nil || !setResp.Changed {
		t.Fatalf("offline config.set v2 failed: resp=%+v err=%v", setResp, setErr)
	}
	// Invalid font size must be rejected without corrupting persisted config.
	badFont := 999
	if _, badErr := eng1.ExecuteAction(ctx, ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: p405MarshalRaw(t, model.ConfigSetRequest{FontSize: &badFont}),
	}); badErr == nil {
		t.Fatal("expected invalid font_size=999 to be rejected")
	}
	if got := eng1.getConfig(); got.Theme != "dark" || got.FontSize != 18 {
		t.Fatalf("invalid config.set corrupted config: theme=%q font=%d", got.Theme, got.FontSize)
	}
	// Rollback to v1 (light, 15) and verify repaired state persists across restart.
	rbResp, rbErr := eng1.ExecuteAction(ctx, ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionConfigRollback,
		Params: p405MarshalRaw(t, model.ConfigRollbackRequest{TargetVersion: v1Version}),
	})
	if rbErr != nil || !rbResp.Changed {
		t.Fatalf("offline config.rollback failed: resp=%+v err=%v", rbResp, rbErr)
	}
	if got := eng1.getConfig(); got.Theme != "light" || got.FontSize != 15 {
		t.Fatalf("rollback did not restore v1 config: theme=%q font=%d", got.Theme, got.FontSize)
	}

	// Restricted segment attempt caller MUST be denied config.set (zero privilege escalation).
	restrictedCaller := model.CallerIdentity{
		Kind:           model.CallerSegmentAttempt,
		ID:             "child-restricted-p405",
		SegmentID:      "seg-child-p405",
		AllowedActions: []model.ActionName{model.ActionStatusGet},
	}
	if _, escErr := eng1.ExecuteAction(ctx, restrictedCaller, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: p405MarshalRaw(t, model.ConfigSetRequest{Theme: &darkTheme}),
	}); escErr == nil || escErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted child config.set, got %v", escErr)
	}

	// 6. History readback offline without any model connected.
	histResp, histRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/history/recent?limit=10", nil, nil)
	if histResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/history/recent failed: %d %s", histResp.StatusCode, string(histRaw))
	}
	if count := strings.Count(string(histRaw), "P4-05 首启无模型留言"); count != 1 {
		t.Fatalf("expected message recorded exactly once (zero duplicate writes), got count=%d body=%s", count, string(histRaw))
	}

	// 7. Exit boundary: detaching BOTH desktop and CLI clients MUST leave Core running and preserve all state.
	for _, cid := range []string{"desktop-p405-primary", "cli-p405-primary"} {
		dResp, dRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/clients/"+cid+"/detach", nil, nil)
		if dResp.StatusCode != http.StatusOK || !strings.Contains(string(dRaw), `"core_running":true`) {
			t.Fatalf("detach %s failed: %d %s", cid, dResp.StatusCode, string(dRaw))
		}
	}
	stResp, stRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/status", nil, nil)
	if stResp.StatusCode != http.StatusOK || !strings.Contains(string(stRaw), firstInstanceID) {
		t.Fatalf("Core did not remain running after all clients detached: %d %s", stResp.StatusCode, string(stRaw))
	}
	snapBeforeRestart := eng1.Snapshot()
	if snapBeforeRestart.Status.AgentConnected {
		t.Fatal("expected model-free standalone Core to have AgentConnected=false")
	}
	if snapBeforeRestart.Status.PendingQueue != 1 || len(snapBeforeRestart.Reminders) != 1 {
		t.Fatalf("unexpected pre-restart state: pending=%d reminders=%d",
			snapBeforeRestart.Status.PendingQueue, len(snapBeforeRestart.Reminders))
	}

	// 8. Clean stop -> ipc.json removed -> restart on same dataDir -> zero loss & zero duplicates.
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	eng1Closed = true
	if _, err := os.Stat(filepath.Join(dataDir, "ipc.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ipc.json removed after clean stop, stat err=%v", err)
	}

	eng2, cfg2, err := StartLocal(ctx, LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: p405NewOwnerToken(t),
	})
	if err != nil {
		t.Fatalf("StartLocal restart eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if eng2.InstanceID() == firstInstanceID {
		t.Fatalf("expected fresh InstanceID after restart, still %q", firstInstanceID)
	}
	if cfg2.Theme != "light" || cfg2.FontSize != 15 {
		t.Fatalf("repaired settings not preserved across restart: theme=%q font=%d", cfg2.Theme, cfg2.FontSize)
	}
	snapAfterRestart := eng2.Snapshot()
	if snapAfterRestart.Status.PendingQueue != 1 {
		t.Fatalf("expected PendingQueue=1 after restart, got %d", snapAfterRestart.Status.PendingQueue)
	}
	if len(snapAfterRestart.Reminders) != 1 {
		t.Fatalf("expected 1 reminder after restart (zero duplicate), got %d", len(snapAfterRestart.Reminders))
	}
	if count := strings.Count(mustMarshalString(t, snapAfterRestart.Messages), "P4-05 首启无模型留言"); count != 1 {
		t.Fatalf("expected message count=1 after restart, got %d", count)
	}
}

// TestP405_V405_DailyUseSimulatedHarnessTasksDeliverablesRestartAndExitBoundary
// exercises the full simulated daily-use lifecycle (D152, D158, V4-05) from an
// empty directory through model-free reminders, simulated-harness conversation,
// worktree-isolated deliverable tasks, background waiting, client exit boundary,
// restart, and simulated next-day continuation.
func TestP405_V405_DailyUseSimulatedHarnessTasksDeliverablesRestartAndExitBoundary(t *testing.T) {
	startTime := time.Now()
	var memBefore, memAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&memBefore)

	ctx := context.Background()
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	clk := newControllableClock(time.Date(2026, 12, 20, 9, 0, 0, 0, shanghai))

	// Isolated Git repo with master's uncommitted WIP file (must never be overwritten).
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"internal/app/feature.go": "package app\n\nconst Version = \"v1\"\n",
		"README.md":               "# P4-05 Daily Repo\n",
	})
	wipPath := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(wipPath, []byte("# P4-05 Daily Repo\n\nMASTER_UNCOMMITTED_WIP_DO_NOT_OVERWRITE\n"), 0o644); err != nil {
		t.Fatalf("write master WIP: %v", err)
	}
	_, wipHashBefore, _, err := hashFile(wipPath)
	if err != nil {
		t.Fatalf("hashFile before: %v", err)
	}

	simACP := &p405SimACPFactory{}
	simACP.onPrompt = func(_ context.Context, h model.HarnessKind, _ string, text string, emit func(model.TurnEvent)) (string, error) {
		reply := fmt.Sprintf("已由模拟底座 %s 完成响应。", h)
		if strings.Contains(text, "晨间巡检") {
			reply = "收到晨间巡检安排：已记录看板交付任务并保持工作副本隔离。"
		}
		if emit != nil {
			emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
			emit(model.TurnEvent{Type: model.TurnEventTurnDone})
		}
		return reply, nil
	}

	startEng := func() *Engine {
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false
		cfg.Harness.Kind = model.HarnessClaude
		cfg.Harness.Model = "claude-sonnet-4"
		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			ConfigPath:        filepath.Join(dataDir, "config.json"),
			NewACPClient:      simACP.New,
			SchedulerInterval: time.Hour,
			Now:               clk.Now,
			DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		return eng
	}

	eng1 := startEng()
	eng1Closed := false
	t.Cleanup(func() {
		if !eng1Closed {
			_ = eng1.Close()
		}
	})
	ipc1 := eng1.IPCInfo()
	firstInstanceID := eng1.InstanceID()

	// Step 1: Deterministic model-free reminder fires BEFORE any ACP start/prompt (0 inference calls).
	remResp, remRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/reminders", nil, model.ReminderAddRequest{
		Text: "晨间确定性通知：检查单机备份",
		When: "+5m",
	})
	if remResp.StatusCode != http.StatusCreated {
		t.Fatalf("create deterministic reminder: %d %s", remResp.StatusCode, string(remRaw))
	}
	var rem model.Reminder
	if err := json.Unmarshal(remRaw, &rem); err != nil {
		t.Fatalf("unmarshal reminder: %v", err)
	}

	clk.Advance(6 * time.Minute)
	eng1.runSchedulerTick(ctx)

	if simACP.startCount.Load() != 0 || simACP.promptCount.Load() != 0 {
		t.Fatalf("deterministic reminder woke simulated model: starts=%d prompts=%d",
			simACP.startCount.Load(), simACP.promptCount.Load())
	}
	trigResp, trigRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/reminders/triggers?pending_view=1", nil, nil)
	if trigResp.StatusCode != http.StatusOK || !strings.Contains(string(trigRaw), rem.ID) {
		t.Fatalf("expected pending-view trigger for %s: %d %s", rem.ID, trigResp.StatusCode, string(trigRaw))
	}

	// Step 2: Simulated harness daily conversation on main.
	if err := eng1.Send(model.Command{
		Kind: model.CmdSendMessage,
		Text: "今天做一次晨间巡检，准备两项本地交付任务。",
	}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}
	p405WaitCond(t, 4*time.Second, "simulated Dot reply on main", func() bool {
		snap := eng1.Snapshot()
		return len(snap.Messages) >= 2 && !snap.Status.Busy
	})
	mainSegID := eng1.Snapshot().Status.SegmentID
	if mainSegID == "" {
		t.Fatal("expected non-empty main SegmentID")
	}

	// Step 3: Create deliverable task in isolated worktree, active waiting task, and cancelled task.
	for _, spec := range []model.TaskCreateRequest{
		{ID: "task-p405-deliverable", Title: "生成构建与打包验收差异", RootPath: repoDir},
		{ID: "task-p405-active", Title: "后台等待外部检查", RootPath: repoDir},
		{ID: "task-p405-cancelled", Title: "已撤销的临时实验", RootPath: repoDir},
	} {
		tResp, tRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks", nil, spec)
		if tResp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s failed: %d %s", spec.ID, tResp.StatusCode, string(tRaw))
		}
	}

	// Provision isolated worktree for task-p405-deliverable and write a real deliverable artifact.
	wtRes, wtErr := eng1.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:          "task-p405-deliverable",
		SegmentID:       mainSegID,
		SourceDir:       repoDir,
		WritableTargets: []string{"internal/app/feature.go"},
		Reason:          "p405_daily_deliverable_verification",
	})
	if wtErr != nil {
		t.Fatalf("PrepareWorkCopy: %v", wtErr)
	}
	deliverablePath, wErr := eng1.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    wtRes.Lease.LeaseID,
		SegmentID:  mainSegID,
		TargetPath: "internal/app/feature.go",
		Content:    []byte("package app\n\nconst Version = \"v2-p405-verified\"\n"),
	})
	if wErr != nil {
		t.Fatalf("WriteManagedFile deliverable: %v", wErr)
	}
	// Report deliverable evidence and mark task-p405-deliverable completed.
	rResp, rRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p405-deliverable/report", nil, map[string]any{
		"note":     "deliverable written in isolated worktree; master WIP untouched",
		"evidence": deliverablePath + " | go test ./internal/core/... PASS",
	})
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("report deliverable: %d %s", rResp.StatusCode, string(rRaw))
	}
	cResp, cRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p405-deliverable/complete", nil, map[string]any{
		"note": "verified deliverable ready for master review",
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("complete deliverable task: %d %s", cResp.StatusCode, string(cRaw))
	}

	// Fork a dedicated task segment for task-p405-active so its armed wait ticket is
	// cleanly isolated from cancelling unrelated tasks (D159/D146), then cancel task-p405-cancelled.
	forkResp, forkRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/segments/fork", nil, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "task/p405-active",
		Role:            model.SegmentRoleTask,
		TaskID:          "task-p405-active",
		Brief:           "后台等待本地构建与检查回执",
	})
	if forkResp.StatusCode != http.StatusCreated && forkResp.StatusCode != http.StatusOK {
		t.Fatalf("fork segment for task-p405-active: %d %s", forkResp.StatusCode, string(forkRaw))
	}
	var forkData struct {
		Segment model.SegmentNode `json:"segment"`
	}
	if err := json.Unmarshal(forkRaw, &forkData); err != nil || forkData.Segment.SegmentID == "" {
		t.Fatalf("unmarshal forked task segment: err=%v raw=%s", err, string(forkRaw))
	}
	noYield := false
	if _, err := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TicketID:           "wt-p405-bg-check",
		TaskID:             "task-p405-active",
		SegmentID:          forkData.Segment.SegmentID,
		BranchRef:          "task/p405-active",
		TargetKind:         model.WaitTargetExternalCheck,
		TargetRef:          "klarkxy/dorothy#36",
		DeadlineAt:         clk.Now().Add(48 * time.Hour),
		ResponsibilityNote: "等待本地构建核对回执",
		YieldActiveSlot:    &noYield,
	}, nil); err != nil {
		t.Fatalf("RegisterAndYieldWait: %v", err)
	}
	canResp, canRaw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p405-cancelled/cancel", nil, map[string]string{
		"reason": "master_cancelled_in_daily_use",
	})
	if canResp.StatusCode != http.StatusOK {
		t.Fatalf("cancel task-p405-cancelled: %d %s", canResp.StatusCode, string(canRaw))
	}

	// Step 4: Client exit boundary — attach desktop & CLI, then detach BOTH while active task & wait ticket exist.
	for _, req := range []model.ClientAttachRequest{
		{ClientID: "desktop-p405-daily", Kind: model.ClientKindDesktop},
		{ClientID: "cli-p405-daily", Kind: model.ClientKindCLI},
	} {
		resp, raw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/clients/attach", nil, req)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attach %s: %d %s", req.ClientID, resp.StatusCode, string(raw))
		}
	}
	for _, cid := range []string{"desktop-p405-daily", "cli-p405-daily"} {
		resp, raw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/clients/"+cid+"/detach", nil, nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"core_running":true`) {
			t.Fatalf("detach %s failed: %d %s", cid, resp.StatusCode, string(raw))
		}
	}
	// Core MUST still be alive with the exact same InstanceID and active task intact.
	if eng1.InstanceID() != firstInstanceID {
		t.Fatalf("InstanceID changed on client detach")
	}
	if resp, raw := p405HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/tasks/task-p405-active", nil, nil); resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"cancelled"`) {
		t.Fatalf("active task lost or mutated after client detach: %d %s", resp.StatusCode, string(raw))
	}

	// Step 5: Stop Core, advance clock to simulated next day (+18h), restart Core on same dataDir.
	promptsBeforeRestart := simACP.promptCount.Load()
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	eng1Closed = true

	clk.Advance(18 * time.Hour)
	eng2 := startEng()
	defer func() { _ = eng2.Close() }()
	ipc2 := eng2.IPCInfo()

	if eng2.InstanceID() == firstInstanceID {
		t.Fatalf("expected new InstanceID after restart")
	}

	// Re-run scheduler on day 2: day-1 one-shot reminder must NOT duplicate-fire.
	eng2.runSchedulerTick(ctx)
	if simACP.promptCount.Load() != promptsBeforeRestart {
		t.Fatalf("unexpected model wakeup on restart/day-2 tick: before=%d after=%d",
			promptsBeforeRestart, simACP.promptCount.Load())
	}
	trigList, err := eng2.store.ListReminderTriggers(rem.ID, false)
	if err != nil {
		t.Fatalf("ListReminderTriggers: %v", err)
	}
	if len(trigList) != 1 {
		t.Fatalf("expected exactly 1 trigger for day-1 reminder across restart (zero duplicate), got %d", len(trigList))
	}

	// Verify completed deliverable is locatable, active task & wait ticket survived, cancelled task did NOT resurrect.
	dlvResp, dlvRaw := p405HTTPDo(t, ipc2.Addr, ipc2.Token, http.MethodGet, "/v1/tasks/task-p405-deliverable", nil, nil)
	if dlvResp.StatusCode != http.StatusOK || !strings.Contains(string(dlvRaw), `"completed"`) || !strings.Contains(string(dlvRaw), "feature.go") {
		t.Fatalf("completed deliverable task not locatable after restart: %d %s", dlvResp.StatusCode, string(dlvRaw))
	}
	if _, err := os.Stat(deliverablePath); err != nil {
		t.Fatalf("deliverable file missing on disk after restart: %v", err)
	}
	actResp, actRaw := p405HTTPDo(t, ipc2.Addr, ipc2.Token, http.MethodGet, "/v1/tasks/task-p405-active", nil, nil)
	if actResp.StatusCode != http.StatusOK || !strings.Contains(string(actRaw), `"task-p405-active"`) {
		t.Fatalf("active task lost across restart: %d %s", actResp.StatusCode, string(actRaw))
	}
	ticket, okTicket, err := eng2.store.GetWaitTicket("wt-p405-bg-check")
	if err != nil || !okTicket || ticket.Status != model.WaitTicketStatusArmed {
		t.Fatalf("armed wait ticket did not survive restart: ok=%v ticket=%+v err=%v", okTicket, ticket, err)
	}
	canAfterResp, canAfterRaw := p405HTTPDo(t, ipc2.Addr, ipc2.Token, http.MethodGet, "/v1/tasks/task-p405-cancelled", nil, nil)
	if canAfterResp.StatusCode != http.StatusOK || !strings.Contains(string(canAfterRaw), `"cancelled"`) {
		t.Fatalf("cancelled task resurrected after restart: %d %s", canAfterResp.StatusCode, string(canAfterRaw))
	}

	// Verify master's uncommitted WIP file was NEVER overwritten.
	_, wipHashAfter, _, err := hashFile(wipPath)
	if err != nil {
		t.Fatalf("hashFile after: %v", err)
	}
	if wipHashBefore != wipHashAfter {
		t.Fatalf("blocking violation: master WIP file mutated! before=%s after=%s", wipHashBefore, wipHashAfter)
	}

	// Verify per-segment Markdown document exists and RebuildSegmentIndexFromDocs succeeds on a fresh DB.
	segNode, okSeg, err := eng2.store.GetSegmentNode(mainSegID)
	if err != nil || !okSeg || segNode.MarkdownPath == "" {
		t.Fatalf("missing main segment doc metadata after restart: ok=%v node=%+v err=%v", okSeg, segNode, err)
	}
	if _, err := os.Stat(segNode.MarkdownPath); err != nil {
		t.Fatalf("main segment markdown missing at %q: %v", segNode.MarkdownPath, err)
	}
	rebuildStore, err := storage.Open(filepath.Join(t.TempDir(), "rebuild.db"))
	if err != nil {
		t.Fatalf("open rebuild store: %v", err)
	}
	defer func() { _ = rebuildStore.Close() }()
	docStore, err := storage.NewSegmentDocStore(dataDir)
	if err != nil {
		t.Fatalf("NewSegmentDocStore: %v", err)
	}
	rebuilt, err := rebuildStore.RebuildSegmentIndexFromDocs(docStore)
	if err != nil || rebuilt < 1 {
		t.Fatalf("RebuildSegmentIndexFromDocs failed: rebuilt=%d err=%v", rebuilt, err)
	}

	runtime.ReadMemStats(&memAfter)
	heapDeltaKB := (int64(memAfter.HeapAlloc) - int64(memBefore.HeapAlloc)) / 1024
	t.Logf("P4-05 core telemetry: elapsed=%s acp_starts=%d acp_prompts=%d reminder_triggers=%d rebuilt_segments=%d heap_before_kb=%d heap_after_kb=%d heap_delta_kb=%d",
		time.Since(startTime).Round(time.Millisecond),
		simACP.startCount.Load(),
		simACP.promptCount.Load(),
		len(trigList),
		rebuilt,
		memBefore.HeapAlloc/1024,
		memAfter.HeapAlloc/1024,
		heapDeltaKB,
	)
}

func p405MarshalRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func mustMarshalString(t *testing.T, v any) string {
	t.Helper()
	return string(p405MarshalRaw(t, v))
}
