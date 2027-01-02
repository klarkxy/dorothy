package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type p204FakeFactory struct {
	mu          sync.Mutex
	nextSession int
	prompts     []promptRecord
	onStart     func(c *p204FakeClient, opts acpclient.StartOptions) error
	onPrompt    func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error)
}

func (f *p204FakeFactory) New() acpclient.SessionRunner {
	return &p204FakeClient{factory: f}
}

func (f *p204FakeFactory) allPrompts() []promptRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]promptRecord, len(f.prompts))
	copy(out, f.prompts)
	return out
}

type p204FakeClient struct {
	factory   *p204FakeFactory
	mu        sync.Mutex
	alive     bool
	startOpts acpclient.StartOptions
	cancelled []string
}

var _ acpclient.SessionRunner = (*p204FakeClient)(nil)

func (c *p204FakeClient) Start(ctx context.Context, opts acpclient.StartOptions) error {
	c.mu.Lock()
	c.startOpts = opts
	c.mu.Unlock()

	c.factory.mu.Lock()
	fn := c.factory.onStart
	c.factory.mu.Unlock()
	if fn != nil {
		if err := fn(c, opts); err != nil {
			return err
		}
	}

	c.mu.Lock()
	c.alive = true
	c.mu.Unlock()
	return nil
}

func (c *p204FakeClient) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	c.factory.mu.Lock()
	c.factory.nextSession++
	sid := fmt.Sprintf("p204-sess-%03d", c.factory.nextSession)
	c.factory.mu.Unlock()
	return sid, nil
}

func (c *p204FakeClient) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	return acpclient.RestoreMethodResume, nil
}

func (c *p204FakeClient) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	c.mu.Lock()
	opts := c.startOpts
	c.mu.Unlock()

	c.factory.mu.Lock()
	c.factory.prompts = append(c.factory.prompts, promptRecord{
		SessionID: sessionID,
		Text:      text,
		Harness:   opts.Config.Kind,
		CWD:       opts.CWD,
	})
	fn := c.factory.onPrompt
	c.factory.mu.Unlock()

	if fn != nil {
		return fn(ctx, c, sessionID, text, onEvent)
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
	}
	return "end_turn", nil
}

func (c *p204FakeClient) Cancel(ctx context.Context, sessionID string) error {
	c.mu.Lock()
	c.cancelled = append(c.cancelled, sessionID)
	c.mu.Unlock()
	return nil
}

func (c *p204FakeClient) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{ProtocolVersion: 1, AgentName: "p204-fake", CanResume: true, CanLoad: true}
}

func (c *p204FakeClient) Alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.alive
}

func (c *p204FakeClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.alive = false
	return nil
}

func TestP204_DecoupledEventAckDuringBlockedTurn(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	promptEntered := make(chan struct{}, 1)
	releasePrompt := make(chan struct{})

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			select {
			case promptEntered <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return "cancelled", ctx.Err()
			case <-releasePrompt:
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "done"})
				}
				return "end_turn", nil
			}
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		close(releasePrompt)
		_ = eng.Close()
	}()

	// Add a reminder before starting the blocked turn.
	future := time.Now().Add(2 * time.Hour)
	if err := eng.Send(model.Command{Kind: model.CmdAddReminder, Text: "喝水", FireAt: &future}); err != nil {
		t.Fatalf("CmdAddReminder: %v", err)
	}
	rems := eng.Snapshot().Reminders
	if len(rems) != 1 {
		t.Fatalf("expected 1 reminder, got %d", len(rems))
	}
	remID := rems[0].ID

	// Send first message and wait until Prompt is actively blocked.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "长任务一"}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	select {
	case <-promptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocked prompt")
	}

	// While Prompt is blocked, enqueue a 2nd message, then verify control actions respond immediately.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "排队消息二"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	msgs := eng.Snapshot().Messages
	var msg2ID string
	for _, m := range msgs {
		if m.Text == "排队消息二" {
			msg2ID = m.ID
		}
	}
	if msg2ID == "" {
		t.Fatal("expected msg2 ID in history")
	}

	start := time.Now()
	// 1. Pause reminder must respond immediately.
	if err := eng.Send(model.Command{Kind: model.CmdPauseReminder, TargetID: remID}); err != nil {
		t.Fatalf("CmdPauseReminder while blocked: %v", err)
	}
	// 2. Withdraw queued msg2 must respond immediately.
	if err := eng.Send(model.Command{Kind: model.CmdWithdrawMessage, TargetID: msg2ID}); err != nil {
		t.Fatalf("CmdWithdrawMessage while blocked: %v", err)
	}
	// 3. Config update must respond immediately.
	cfg2 := eng.Snapshot().Config
	cfg2.Theme = "dark"
	if err := eng.Send(model.Command{Kind: model.CmdUpdateConfig, Config: &cfg2}); err != nil {
		t.Fatalf("CmdUpdateConfig while blocked: %v", err)
	}
	// 4. Cancel active turn must respond immediately.
	if err := eng.Send(model.Command{Kind: model.CmdCancelTurn}); err != nil {
		t.Fatalf("CmdCancelTurn while blocked: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("control actions took too long while turn was blocked: %v", elapsed)
	}

	// Wait for busy to clear after cancel.
	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatal("engine remained busy after CmdCancelTurn")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Withdrawn msg2 must never have been sent to Prompt.
	for _, p := range factory.allPrompts() {
		if strings.Contains(p.Text, "排队消息二") {
			t.Fatalf("withdrawn message was unexpectedly delivered to Prompt: %q", p.Text)
		}
	}
	if eng.Snapshot().Config.Theme != "dark" {
		t.Fatalf("expected theme=dark, got %q", eng.Snapshot().Config.Theme)
	}
}

func TestP204_D163WakeupRoleAndTurnPhaseTransitions(t *testing.T) {
	if model.WakeupRoleNonHuman.CanPreemptForeground() {
		t.Fatal("non_human wakeup must never preempt foreground")
	}
	if !model.WakeupRoleMaster.CanPreemptForeground() {
		t.Fatal("master wakeup should be eligible for foreground preemption check")
	}

	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	debounceHit := make(chan struct{}, 1)
	proceedToTool := make(chan struct{})
	toolHit := make(chan struct{}, 1)
	finishTurn := make(chan struct{})

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "思考中..."})
			select {
			case debounceHit <- struct{}{}:
			default:
			}
			<-proceedToTool
			onEvent(model.TurnEvent{Type: model.TurnEventToolStart, ToolCallID: "tc-1", ToolTitle: "read_file"})
			select {
			case toolHit <- struct{}{}:
			default:
			}
			<-finishTurn
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "完成了。"})
			return "end_turn", nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "检查阶段切换"}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-debounceHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streaming_debounce phase")
	}
	if got := eng.TurnPhase(); got != model.TurnPhaseStreamingDebounce {
		t.Fatalf("expected TurnPhaseStreamingDebounce, got %q", got)
	}
	if eng.CanPreemptActiveTurn(model.WakeupRoleNonHuman) {
		t.Fatal("non_human must not preempt during streaming_debounce")
	}
	if !eng.CanPreemptActiveTurn(model.WakeupRoleMaster) {
		t.Fatal("master should be allowed to preempt during streaming_debounce")
	}

	close(proceedToTool)
	select {
	case <-toolHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for constructing phase")
	}
	if got := eng.TurnPhase(); got != model.TurnPhaseConstructing {
		t.Fatalf("expected TurnPhaseConstructing after TurnEventToolStart, got %q", got)
	}
	if eng.CanPreemptActiveTurn(model.WakeupRoleMaster) {
		t.Fatal("master must not preempt once turn entered constructing phase")
	}

	close(finishTurn)
	dotEv := waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	deadline := time.Now().Add(2 * time.Second)
	for eng.TurnPhase() != model.TurnPhaseIdle {
		if time.Now().After(deadline) {
			t.Fatalf("expected TurnPhaseIdle after completion, got %q", eng.TurnPhase())
		}
		time.Sleep(10 * time.Millisecond)
	}

	seg := eng.Snapshot().Segment
	if seg.LastConfirmedMsgID != dotEv.Message.ID {
		t.Fatalf("expected LastConfirmedMsgID=%q, got %q", dotEv.Message.ID, seg.LastConfirmedMsgID)
	}
}

func TestP204_V212_FourStateIntentRecoveryAndDuplicateWriteGuard(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := dataDir + "/dorothy.db"

	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	hist, err := storage.NewHistoryLog(dataDir + "/history")
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}

	// Item 1: already replied in HistoryLog, crashed while still QueueProcessing -> must finalize as QueueDone without resending.
	m1, err := hist.Append(model.SpeakerMaster, "已回复但崩溃前未标完成", "seg-001", "")
	if err != nil {
		t.Fatalf("append m1: %v", err)
	}
	d1, err := hist.Append(model.SpeakerDot, "这条回复已经落盘了", "seg-001", "")
	if err != nil {
		t.Fatalf("append d1: %v", err)
	}
	q1, err := st.EnqueueWithMeta(model.QueueMasterMessage, masterMessagePayload{MsgID: m1.ID, Text: m1.Text}, m1.ID, model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q1: %v", err)
	}
	if _, ok, err := st.ClaimNext(); err != nil || !ok {
		t.Fatalf("claim q1: ok=%v err=%v", ok, err)
	}

	// Item 2: cancelled before crash -> must remain QueueCancelled, never resurrect.
	m2, err := hist.Append(model.SpeakerMaster, "已撤回的消息", "seg-001", "")
	if err != nil {
		t.Fatalf("append m2: %v", err)
	}
	q2, err := st.EnqueueWithMeta(model.QueueMasterMessage, masterMessagePayload{MsgID: m2.ID, Text: m2.Text}, m2.ID, model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q2: %v", err)
	}
	if _, err := st.CancelQueueItemByRef(m2.ID, "withdrawn_by_master"); err != nil {
		t.Fatalf("cancel q2: %v", err)
	}

	// Item 3: interrupted before any Dot reply -> must resume on restart.
	m3, err := hist.Append(model.SpeakerMaster, "中断未回复的消息", "seg-001", "")
	if err != nil {
		t.Fatalf("append m3: %v", err)
	}
	q3, err := st.EnqueueWithMeta(model.QueueMasterMessage, masterMessagePayload{MsgID: m3.ID, Text: m3.Text}, m3.ID, model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q3: %v", err)
	}
	if _, ok, err := st.ClaimNext(); err != nil || !ok {
		t.Fatalf("claim q3: ok=%v err=%v", ok, err)
	}

	// Dispatched-without-evidence managed write intent -> must survive restart and block duplicate write.
	intentRec, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-1",
		OpID:      "op-ext-1",
		TargetID:  "target-42",
		Action:    "external_write",
	})
	if err != nil {
		t.Fatalf("BeginWriteIntent: %v", err)
	}
	if err := st.MarkWriteIntentDispatched(intentRec.Key); err != nil {
		t.Fatalf("MarkWriteIntentDispatched: %v", err)
	}
	_ = st.Close()

	// Boot Engine on the recovered dataDir.
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	factory := &p204FakeFactory{}
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Wait for item 3 to be delivered.
	deadline := time.Now().Add(3 * time.Second)
	for len(factory.allPrompts()) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for interrupted item 3 to resume")
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	prompts := factory.allPrompts()
	if len(prompts) != 1 {
		t.Fatalf("expected exactly 1 prompt (item 3 only), got %d", len(prompts))
	}
	if !strings.Contains(prompts[0].Text, "中断未回复的消息") {
		t.Fatalf("expected resumed prompt for item 3, got %q", prompts[0].Text)
	}
	_ = d1

	// Verify queue states in store.
	seq1, _ := storage.ParseQueueSeq(q1.ID)
	seq2, _ := storage.ParseQueueSeq(q2.ID)
	seq3, _ := storage.ParseQueueSeq(q3.ID)
	it1, _, _ := eng.store.GetQueueItem(seq1)
	it2, _, _ := eng.store.GetQueueItem(seq2)
	it3, _, _ := eng.store.GetQueueItem(seq3)
	if it1.Status != model.QueueDone {
		t.Fatalf("expected q1 finalized as QueueDone, got %q", it1.Status)
	}
	if it2.Status != model.QueueCancelled {
		t.Fatalf("expected q2 to stay QueueCancelled, got %q", it2.Status)
	}
	if it3.Status != model.QueueDone {
		t.Fatalf("expected q3 completed as QueueDone, got %q", it3.Status)
	}

	// Verify duplicate write to same (Action, TargetID) is blocked by dispatched_unverified intent.
	if _, err := eng.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-002",
		AttemptID: "att-2",
		OpID:      "op-ext-2",
		TargetID:  "target-42",
		Action:    "external_write",
	}); !errors.Is(err, storage.ErrUnverifiedIntentExists) {
		t.Fatalf("expected ErrUnverifiedIntentExists for duplicate write, got %v", err)
	}
	if rec, found, err := eng.CheckUnverifiedIntent("external_write", "target-42"); err != nil || !found || rec.Key != intentRec.Key {
		t.Fatalf("expected unverified intent %q, got found=%v rec=%+v err=%v", intentRec.Key, found, rec, err)
	}
}

func TestP204_V236_OfflineParkingWithdrawAndReconnectOrder(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	var driverOnline atomic.Bool
	factory := &p204FakeFactory{
		onStart: func(c *p204FakeClient, opts acpclient.StartOptions) error {
			if !driverOnline.Load() {
				return errors.New("acp binary offline")
			}
			return nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Also seed a reminder and a cognition while offline, then pause reminder and modify cognition (V2-36).
	future := time.Now().Add(3 * time.Hour)
	if err := eng.Send(model.Command{Kind: model.CmdAddReminder, Text: "离线提醒", FireAt: &future}); err != nil {
		t.Fatalf("CmdAddReminder offline: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdAddCognition, Text: "初始认知目标", Reason: "offline seed"}); err != nil {
		t.Fatalf("CmdAddCognition offline: %v", err)
	}
	remID := eng.Snapshot().Reminders[0].ID
	cogID := eng.Snapshot().Cognitions[0].ID

	// Send 3 messages while driver is offline.
	for _, txt := range []string{"离线消息一", "离线消息二-撤回", "离线消息三"} {
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: txt}); err != nil {
			t.Fatalf("Send %q: %v", txt, err)
		}
	}

	// Wait until all 3 items are parked in QueueWaitingDriver (not QueueFailed).
	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.WaitingQueue < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("expected 3 waiting queue items while offline, got %d", eng.Snapshot().Status.WaitingQueue)
		}
		time.Sleep(15 * time.Millisecond)
	}

	items, err := eng.store.ListQueueItems()
	if err != nil {
		t.Fatalf("ListQueueItems: %v", err)
	}
	for _, it := range items {
		if it.Status == model.QueueFailed {
			t.Fatalf("offline item must park in waiting_driver, not QueueFailed: %+v", it)
		}
	}

	// While offline: withdraw message 2, pause reminder, and modify cognition target.
	var msg2ID string
	for _, m := range eng.Snapshot().Messages {
		if m.Text == "离线消息二-撤回" {
			msg2ID = m.ID
		}
	}
	if msg2ID == "" {
		t.Fatal("msg2ID not found")
	}
	if err := eng.Send(model.Command{Kind: model.CmdWithdrawMessage, TargetID: msg2ID}); err != nil {
		t.Fatalf("CmdWithdrawMessage: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdPauseReminder, TargetID: remID}); err != nil {
		t.Fatalf("CmdPauseReminder offline: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdUpdateCognition, TargetID: cogID, Text: "修改后的最新认知目标", Reason: "offline update"}); err != nil {
		t.Fatalf("CmdUpdateCognition offline: %v", err)
	}

	// Withdrawn message must be excluded from Snapshot, ActionHistoryRecent/Search/Get,
	// and rejected as an agreement source (V2-36).
	ownerCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "test-owner"}
	for _, m := range eng.Snapshot().Messages {
		if m.ID == msg2ID {
			t.Fatalf("withdrawn message %q leaked into Snapshot().Messages", msg2ID)
		}
	}
	if _, execErr := eng.ExecuteAction(context.Background(), ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionHistoryGet, TargetID: msg2ID,
	}); execErr == nil || execErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for withdrawn history.get, got %+v", execErr)
	}
	rawAg, _ := json.Marshal(model.AgreementAddRequest{Text: "不应生效的约定", SourceMsgID: msg2ID})
	if _, execErr := eng.ExecuteAction(context.Background(), ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionAgreementAdd, Params: rawAg,
	}); execErr == nil || execErr.Code != "invalid_source_msg" {
		t.Fatalf("expected invalid_source_msg for withdrawn message in agreement.add, got %+v", execErr)
	}
	rawSearch, _ := json.Marshal(map[string]any{"query": "离线消息二-撤回", "limit": 10})
	if resp, execErr := eng.ExecuteAction(context.Background(), ownerCaller, model.ActionInvokeRequest{
		Action: model.ActionHistorySearch, Params: rawSearch,
	}); execErr != nil {
		t.Fatalf("history.search failed: %+v", execErr)
	} else if hits, ok := resp.Data.([]model.HistorySearchHit); !ok || len(hits) != 0 {
		t.Fatalf("expected withdrawn message excluded from history.search, got %+v", resp.Data)
	}

	// Bring driver online and trigger multiple reconnect notifications (V2-36).
	driverOnline.Store(true)
	resumed, err := eng.NotifyDriverAvailable()
	if err != nil {
		t.Fatalf("NotifyDriverAvailable #1: %v", err)
	}
	if resumed != 2 {
		t.Fatalf("expected 2 remaining items resumed, got %d", resumed)
	}
	// Repeated reconnect notifications must be idempotent and never duplicate delivery.
	if r2, err := eng.NotifyDriverAvailable(); err != nil || r2 != 0 {
		t.Fatalf("NotifyDriverAvailable #2: expected (0, nil), got (%d, %v)", r2, err)
	}
	if r3, err := eng.NotifyDriverAvailable(); err != nil || r3 != 0 {
		t.Fatalf("NotifyDriverAvailable #3: expected (0, nil), got (%d, %v)", r3, err)
	}

	// Wait for both remaining messages to complete.
	deadline = time.Now().Add(3 * time.Second)
	for len(factory.allPrompts()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for resumed prompts, got %d", len(factory.allPrompts()))
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	prompts := factory.allPrompts()
	if len(prompts) != 2 {
		t.Fatalf("expected exactly 2 prompts after reconnect, got %d", len(prompts))
	}
	if !strings.Contains(prompts[0].Text, "离线消息一") || !strings.Contains(prompts[1].Text, "离线消息三") {
		t.Fatalf("expected FIFO order [一, 三], got [%q, %q]", prompts[0].Text, prompts[1].Text)
	}
	// Wakeup prompt must carry the latest updated cognition state and never include withdrawn message.
	if !strings.Contains(prompts[0].Text, "修改后的最新认知目标") {
		t.Fatalf("expected resumed wakeup prompt to carry updated cognition target, got %q", prompts[0].Text)
	}
	for _, p := range prompts {
		if strings.Contains(p.Text, "离线消息二-撤回") {
			t.Fatalf("withdrawn message resurrected on reconnect: %q", p.Text)
		}
	}
	if eng.Snapshot().Reminders[0].Status != model.ReminderPaused {
		t.Fatalf("expected paused reminder to stay paused across reconnect, got %q", eng.Snapshot().Reminders[0].Status)
	}

	// Verify Snapshot exposes 2 non-withdrawn master messages and raw HistoryLog has no duplicates.
	visibleMasters := 0
	for _, m := range eng.Snapshot().Messages {
		if m.Speaker == model.SpeakerMaster {
			visibleMasters++
		}
	}
	if visibleMasters != 2 {
		t.Fatalf("expected 2 visible non-withdrawn master messages in Snapshot, got %d", visibleMasters)
	}
	rawMsgs, err := eng.history.Recent(20)
	if err != nil {
		t.Fatalf("history.Recent: %v", err)
	}
	rawMasters := 0
	for _, m := range rawMsgs {
		if m.Speaker == model.SpeakerMaster {
			rawMasters++
		}
	}
	if rawMasters != 3 {
		t.Fatalf("expected exactly 3 raw append-only master entries (no duplicates on reconnect), got %d", rawMasters)
	}
}

func TestP204_V237_MidTurnHarnessSwitchStaleCallbackAndDreamCursor(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "claude-sonnet"
	cfg.Dream.Enabled = false

	oldPromptEntered := make(chan struct{}, 1)
	releaseOldPrompt := make(chan struct{})
	var dreamShouldFail atomic.Bool

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			// Isolated dream prompt detection.
			if strings.Contains(text, "梦境") || strings.Contains(text, "dream") || strings.Contains(text, "JSON") {
				if dreamShouldFail.Load() {
					return "", errors.New("dream model disconnected mid-pass")
				}
			}
			c.mu.Lock()
			kind := c.startOpts.Config.Kind
			c.mu.Unlock()
			if kind == model.HarnessClaude {
				select {
				case oldPromptEntered <- struct{}{}:
				default:
				}
				// Simulate a stubborn old driver that ignores ctx cancel briefly and emits a stale late delta.
				<-releaseOldPrompt
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "陈旧旧引擎晚到回复"})
				}
				return "end_turn", nil
			}
			if onEvent != nil {
				onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "新引擎 Codex 正常回复"})
			}
			return "end_turn", nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Seed agreement, cognition, and reminder to verify continuity across harness switch (V2-37).
	seedMsg, err := eng.history.Append(model.SpeakerMaster, "请始终保持中文回复", "seg-000", "")
	if err != nil {
		t.Fatalf("seed master message: %v", err)
	}
	if _, err := eng.store.AddAgreement("始终保持中文回复", seedMsg.ID, seedMsg.Text); err != nil {
		t.Fatalf("AddAgreement: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdAddCognition, Text: "主人偏好简洁结论", Reason: "seed"}); err != nil {
		t.Fatalf("CmdAddCognition: %v", err)
	}
	future := time.Now().Add(4 * time.Hour)
	if err := eng.Send(model.Command{Kind: model.CmdAddReminder, Text: "跨驱动提醒", FireAt: &future}); err != nil {
		t.Fatalf("CmdAddReminder: %v", err)
	}

	evCh, unsub := eng.Subscribe()
	defer unsub()

	// Start turn 1 on Claude.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "旧引擎中的消息"}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	select {
	case <-oldPromptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Claude prompt")
	}

	// Updating next-turn-only Effort must NOT increment DriverEpoch or cancel the active turn.
	epochBeforeEffort := eng.DriverEpoch()
	effortCfg := eng.Snapshot().Config
	effortCfg.Harness.Effort = "high"
	if err := eng.Send(model.Command{Kind: model.CmdUpdateConfig, Config: &effortCfg}); err != nil {
		t.Fatalf("CmdUpdateConfig effort: %v", err)
	}
	if eng.DriverEpoch() != epochBeforeEffort {
		t.Fatalf("next-turn-only Effort change must not bump DriverEpoch: before=%d after=%d", epochBeforeEffort, eng.DriverEpoch())
	}

	epochBefore := eng.DriverEpoch()
	// Switch harness to Codex mid-turn.
	if err := eng.Send(model.Command{
		Kind: model.CmdSwitchHarness,
		Harness: &model.HarnessConfig{
			Kind:  model.HarnessCodex,
			Model: "gpt-5.4",
		},
	}); err != nil {
		t.Fatalf("CmdSwitchHarness: %v", err)
	}
	if eng.DriverEpoch() <= epochBefore {
		t.Fatalf("expected DriverEpoch to increment, before=%d after=%d", epochBefore, eng.DriverEpoch())
	}

	// Release the stale old driver callback.
	close(releaseOldPrompt)
	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for stale turn to unwind")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Stale late reply must NOT appear in HistoryLog, and config/segment must preserve Codex switch.
	// Meanwhile, the non-withdrawn master message "旧引擎中的消息" must stay visible (not in CancelledRefIDs).
	foundInterruptedMaster := false
	for _, m := range eng.Snapshot().Messages {
		if strings.Contains(m.Text, "陈旧旧引擎晚到回复") {
			t.Fatalf("stale late callback leaked into HistoryLog: %+v", m)
		}
		if m.Text == "旧引擎中的消息" {
			foundInterruptedMaster = true
		}
	}
	if !foundInterruptedMaster {
		t.Fatal("non-withdrawn master message interrupted by harness switch must remain visible in Snapshot().Messages")
	}
	if eng.Snapshot().Config.Harness.Kind != model.HarnessCodex {
		t.Fatalf("stale callback clobbered harness config: %q", eng.Snapshot().Config.Harness.Kind)
	}
	if !eng.Snapshot().Segment.NeedsRotation {
		t.Fatal("expected NeedsRotation=true preserved after stale turn unwind")
	}

	// Verify continuity of agreements, cognitions, and reminders across harness switch (V2-37).
	snap := eng.Snapshot()
	if len(snap.Agreements) != 1 || len(snap.Cognitions) != 1 || len(snap.Reminders) != 1 {
		t.Fatalf("expected agreements/cognitions/reminders preserved across switch, got ag=%d cog=%d rem=%d",
			len(snap.Agreements), len(snap.Cognitions), len(snap.Reminders))
	}

	// Send turn 2 -> must run cleanly on Codex.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "新引擎消息"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "新引擎 Codex 正常回复")
	})

	// Failed dream pass must NOT advance LastDreamHistoryMsgID or mutate agreements/cognitions.
	dreamBefore := eng.Snapshot().Dream
	dreamShouldFail.Store(true)
	if _, err := eng.TriggerDream(context.Background(), true); err == nil {
		t.Fatal("expected forced dream to fail when driver disconnects")
	}
	dreamAfter := eng.Snapshot().Dream
	if dreamAfter.LastDreamHistoryMsgID != dreamBefore.LastDreamHistoryMsgID {
		t.Fatalf("failed dream must not advance LastDreamHistoryMsgID: before=%q after=%q",
			dreamBefore.LastDreamHistoryMsgID, dreamAfter.LastDreamHistoryMsgID)
	}
	if dreamAfter.LastFailureAt.IsZero() {
		t.Fatal("expected failed dream to record LastFailureAt")
	}
}

func TestP204_PR47Review_InterleavedHistoryRecoveryAndTurnPhaseReset(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := dataDir + "/dorothy.db"

	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	hist, err := storage.NewHistoryLog(dataDir + "/history")
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}

	// Interleaved history: M1 -> M2 -> 15 system messages -> D1 (explicit ReplyToMsgID=M1.ID).
	m1, err := hist.Append(model.SpeakerMaster, "问题一", "seg-001", "")
	if err != nil {
		t.Fatalf("append m1: %v", err)
	}
	m2, err := hist.Append(model.SpeakerMaster, "问题二-不能被D1吞掉", "seg-001", "")
	if err != nil {
		t.Fatalf("append m2: %v", err)
	}
	for i := 0; i < 15; i++ {
		if _, err := hist.AppendMessage(model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Kind:      model.MessageKindReminder,
			Text:      fmt.Sprintf("sys-%d", i),
			SegmentID: "seg-001",
		}); err != nil {
			t.Fatalf("append sys %d: %v", i, err)
		}
	}
	if _, err := hist.AppendMessage(model.HistoryMessage{
		Speaker:      model.SpeakerDot,
		Text:         "回答一",
		SegmentID:    "seg-001",
		ReplyToMsgID: m1.ID,
	}); err != nil {
		t.Fatalf("append d1: %v", err)
	}

	q1, err := st.EnqueueWithMeta(model.QueueMasterMessage, masterMessagePayload{MsgID: m1.ID, Text: m1.Text}, m1.ID, model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q1: %v", err)
	}
	if _, ok, err := st.ClaimNext(); err != nil || !ok {
		t.Fatalf("claim q1: ok=%v err=%v", ok, err)
	}
	q2, err := st.EnqueueWithMeta(model.QueueMasterMessage, masterMessagePayload{MsgID: m2.ID, Text: m2.Text}, m2.ID, model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q2: %v", err)
	}
	if _, ok, err := st.ClaimNext(); err != nil || !ok {
		t.Fatalf("claim q2: ok=%v err=%v", ok, err)
	}
	// Simulate an unconfirmed turn_reply intent for q2 and a stale persisted TurnPhase from crash.
	ti2, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "epoch-1-a1",
		OpID:      "turn:" + m2.ID,
		TargetID:  m2.ID,
		Action:    "turn_reply",
	})
	if err != nil {
		t.Fatalf("begin turn intent q2: %v", err)
	}
	if err := st.MarkWriteIntentDispatched(ti2.Key); err != nil {
		t.Fatalf("mark turn intent dispatched: %v", err)
	}
	if err := st.SaveSegmentState(model.SegmentState{
		SegmentID: "seg-001",
		TurnPhase: model.TurnPhaseConstructing,
	}); err != nil {
		t.Fatalf("SaveSegmentState: %v", err)
	}
	_ = st.Close()

	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	factory := &p204FakeFactory{}
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Wait for M2 (and ONLY M2) to be resumed and delivered.
	deadline := time.Now().Add(3 * time.Second)
	for len(factory.allPrompts()) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for M2 to resume after restart")
		}
		time.Sleep(15 * time.Millisecond)
	}
	deadline = time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for M2 turn to finish")
		}
		time.Sleep(15 * time.Millisecond)
	}

	prompts := factory.allPrompts()
	if len(prompts) != 1 || !strings.Contains(prompts[0].Text, "问题二-不能被D1吞掉") {
		t.Fatalf("expected exactly 1 resumed prompt for M2 only, got %+v", prompts)
	}
	if eng.Snapshot().Segment.TurnPhase != model.TurnPhaseIdle {
		t.Fatalf("expected Segment.TurnPhase reset to idle after recovery, got %q", eng.Snapshot().Segment.TurnPhase)
	}
	seq1, _ := storage.ParseQueueSeq(q1.ID)
	seq2, _ := storage.ParseQueueSeq(q2.ID)
	it1, _, _ := eng.store.GetQueueItem(seq1)
	it2, _, _ := eng.store.GetQueueItem(seq2)
	if it1.Status != model.QueueDone || it2.Status != model.QueueDone {
		t.Fatalf("expected q1=done and q2=done, got q1=%q q2=%q", it1.Status, it2.Status)
	}
	// Verify no stale unverified turn_reply intents remain after clean retry confirmation.
	if rec, found, err := eng.CheckUnverifiedIntent("turn_reply", m2.ID); err != nil || found {
		t.Fatalf("expected no unverified turn_reply intent remaining for M2, got found=%v rec=%+v err=%v", found, rec, err)
	}
}

func TestP204_PR47Review_HandleSwitchHarnessCrossEpochGuard(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Harness.Kind = model.HarnessCodex
	cfg.Harness.Model = "gpt-5.4"
	cfg.Dream.Enabled = false

	promptEntered := make(chan struct{}, 1)
	releasePrompt := make(chan struct{})
	var cancelled atomic.Bool

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			select {
			case promptEntered <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				cancelled.Store(true)
				return "cancelled", ctx.Err()
			case <-releasePrompt:
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "epoch2-ok"})
				}
				return "end_turn", nil
			}
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		close(releasePrompt)
		_ = eng.Close()
	}()

	// Advance to epoch 2 and start a live turn on epoch 2.
	eng.driverEpoch.Store(2)
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "新代际轮次"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-promptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for epoch-2 turn to enter prompt")
	}

	segBefore := eng.Snapshot().Segment
	if segBefore.ACPSessionID == "" {
		t.Fatal("expected epoch-2 segment to have live ACPSessionID")
	}

	// Simulate a delayed handleSwitchHarness control item from superseded epoch 1.
	if err := eng.handleSwitchHarness("harness_switched", 1); err != nil {
		t.Fatalf("stale handleSwitchHarness: %v", err)
	}
	// Also simulate a delayed handleSwitchHarness at epoch 2 after epoch 2 already committed its session.
	if err := eng.handleSwitchHarness("harness_switched", 2); err != nil {
		t.Fatalf("same-epoch handleSwitchHarness: %v", err)
	}

	if cancelled.Load() {
		t.Fatal("stale handleSwitchHarness must not cancel active epoch-2 turn")
	}
	segAfter := eng.Snapshot().Segment
	if segAfter.ACPSessionID != segBefore.ACPSessionID || segAfter.NeedsRotation {
		t.Fatalf("stale handleSwitchHarness clobbered epoch-2 segment state: before=%+v after=%+v", segBefore, segAfter)
	}
}

func TestP204_PR47Review_WithdrawIPCAndErrorsAndDuplicateEventDedup(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	promptEntered := make(chan struct{}, 1)
	releasePrompt := make(chan struct{})
	var promptCount atomic.Int32

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			n := promptCount.Add(1)
			if n == 1 {
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "first-reply"})
				}
				return "end_turn", nil
			}
			select {
			case promptEntered <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return "cancelled", ctx.Err()
			case <-releasePrompt:
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "second-reply"})
				}
				return "end_turn", nil
			}
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		close(releasePrompt)
		_ = eng.Close()
	}()

	// 1. Duplicate event with same Command.ID must append and execute only once.
	for i := 0; i < 3; i++ {
		if err := eng.Send(model.Command{ID: "dup-cmd-1", Kind: model.CmdSendMessage, Text: "去重消息一"}); err != nil {
			t.Fatalf("Send dup %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for promptCount.Load() < 1 || eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for first turn")
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := promptCount.Load(); got != 1 {
		t.Fatalf("expected duplicate Command.ID to trigger exactly 1 prompt, got %d", got)
	}

	var firstMsgID string
	for _, m := range eng.Snapshot().Messages {
		if m.Text == "去重消息一" {
			firstMsgID = m.ID
		}
	}
	if firstMsgID == "" {
		t.Fatal("firstMsgID not found")
	}

	// 2. WithdrawPendingMessage returns explicit errors for unknown and already-delivered IDs.
	if err := eng.WithdrawPendingMessage("2099-01-01#999"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected storage.ErrNotFound for unknown msgID, got %v", err)
	}
	if err := eng.WithdrawPendingMessage(firstMsgID); !errors.Is(err, ErrMessageNotWithdrawable) {
		t.Fatalf("expected ErrMessageNotWithdrawable for delivered msgID, got %v", err)
	}

	// 3. Block turn 2, enqueue turn 3, then test POST /v1/messages/{id}/withdraw via HTTP IPC.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "阻塞中的消息二"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	select {
	case <-promptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocked turn 2")
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "待撤回消息三"}); err != nil {
		t.Fatalf("Send 3: %v", err)
	}
	var msg3ID string
	for _, m := range eng.Snapshot().Messages {
		if m.Text == "待撤回消息三" {
			msg3ID = m.ID
		}
	}
	if msg3ID == "" {
		t.Fatal("msg3ID not found")
	}

	ipc := eng.IPCInfo()
	// Restricted segment token must receive 403 action_out_of_scope.
	segGrant, err := eng.Auth().IssueSegmentAttempt("seg-restricted", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-a", "task-1"))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	reqRestricted, _ := http.NewRequest(http.MethodPost, ipc.Addr+"/v1/messages/"+url.PathEscape(msg3ID)+"/withdraw", nil)
	reqRestricted.Header.Set("Authorization", "Bearer "+segGrant.Token)
	respR, err := http.DefaultClient.Do(reqRestricted)
	if err != nil {
		t.Fatalf("restricted withdraw request: %v", err)
	}
	_ = respR.Body.Close()
	if respR.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted segment withdraw, got %d", respR.StatusCode)
	}

	// Local CLI / owner token succeeds with 200 OK while turn 2 is still blocked.
	reqOwner, _ := http.NewRequest(http.MethodPost, ipc.Addr+"/v1/messages/"+url.PathEscape(msg3ID)+"/withdraw", nil)
	reqOwner.Header.Set("Authorization", "Bearer "+ipc.Token)
	respO, err := http.DefaultClient.Do(reqOwner)
	if err != nil {
		t.Fatalf("owner withdraw request: %v", err)
	}
	_ = respO.Body.Close()
	if respO.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for owner IPC withdraw, got %d", respO.StatusCode)
	}

	// Already delivered firstMsgID returns 409 Conflict over IPC.
	reqDone, _ := http.NewRequest(http.MethodPost, ipc.Addr+"/v1/messages/"+url.PathEscape(firstMsgID)+"/withdraw", nil)
	reqDone.Header.Set("Authorization", "Bearer "+ipc.Token)
	respD, err := http.DefaultClient.Do(reqDone)
	if err != nil {
		t.Fatalf("delivered withdraw request: %v", err)
	}
	_ = respD.Body.Close()
	if respD.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for already-delivered IPC withdraw, got %d", respD.StatusCode)
	}
}

func TestP204_PR47Review_DreamExcludesWithdrawnAndRestartResumesParkedFIFO(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	var driverOnline atomic.Bool
	var dreamPrompts []string
	var mu sync.Mutex
	factory := &p204FakeFactory{
		onStart: func(c *p204FakeClient, opts acpclient.StartOptions) error {
			if !driverOnline.Load() {
				return errors.New("driver offline")
			}
			return nil
		},
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			if strings.Contains(text, "JSON") {
				mu.Lock()
				dreamPrompts = append(dreamPrompts, text)
				mu.Unlock()
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: `{"ops":[]}`})
				}
				return "end_turn", nil
			}
			if onEvent != nil {
				onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
			}
			return "end_turn", nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Send 2 messages while offline so both park in QueueWaitingDriver.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "停靠首条消息"}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "撤回不得入梦的消息"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.WaitingQueue < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("expected 2 parked items, got %d", eng.Snapshot().Status.WaitingQueue)
		}
		time.Sleep(15 * time.Millisecond)
	}

	var withdrawnID string
	for _, m := range eng.Snapshot().Messages {
		if m.Text == "撤回不得入梦的消息" {
			withdrawnID = m.ID
		}
	}
	if err := eng.WithdrawPendingMessage(withdrawnID); err != nil {
		t.Fatalf("WithdrawPendingMessage: %v", err)
	}

	// Bring driver online WITHOUT calling NotifyDriverAvailable, then send a newer message:
	// strict FIFO must deliver the parked first message ahead of the newer message.
	driverOnline.Store(true)
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "恢复后新到的消息"}); err != nil {
		t.Fatalf("Send 3: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for len(factory.allPrompts()) < 2 || eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for strict FIFO drain, got %d prompts", len(factory.allPrompts()))
		}
		time.Sleep(15 * time.Millisecond)
	}
	prompts := factory.allPrompts()
	if !strings.Contains(prompts[0].Text, "停靠首条消息") || !strings.Contains(prompts[1].Text, "恢复后新到的消息") {
		t.Fatalf("expected strict FIFO [停靠首条消息, 恢复后新到的消息], got [%q, %q]", prompts[0].Text, prompts[1].Text)
	}

	// Trigger dream and confirm withdrawn message is completely excluded from dream prompt.
	if _, err := eng.TriggerDream(context.Background(), true); err != nil {
		t.Fatalf("TriggerDream: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dreamPrompts) != 1 {
		t.Fatalf("expected 1 dream prompt, got %d", len(dreamPrompts))
	}
	if strings.Contains(dreamPrompts[0], "撤回不得入梦的消息") {
		t.Fatalf("withdrawn message leaked into TriggerDream prompt: %q", dreamPrompts[0])
	}
	_ = eng.Close()
}
