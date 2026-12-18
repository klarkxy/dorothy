package core

import (
	"context"
	"errors"
	"fmt"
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
	defer eng.Close()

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
	defer eng.Close()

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
	defer eng.Close()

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

	// Withdraw message 2 while offline.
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

	// Bring driver online and notify availability.
	driverOnline.Store(true)
	resumed, err := eng.NotifyDriverAvailable()
	if err != nil {
		t.Fatalf("NotifyDriverAvailable: %v", err)
	}
	if resumed != 2 {
		t.Fatalf("expected 2 remaining items resumed, got %d", resumed)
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
	for _, p := range prompts {
		if strings.Contains(p.Text, "离线消息二-撤回") {
			t.Fatalf("withdrawn message resurrected on reconnect: %q", p.Text)
		}
	}

	// Verify no duplicate master messages were appended to HistoryLog.
	masterCount := 0
	for _, m := range eng.Snapshot().Messages {
		if m.Speaker == model.SpeakerMaster {
			masterCount++
		}
	}
	if masterCount != 3 {
		t.Fatalf("expected exactly 3 master messages in history (no duplicates on reconnect), got %d", masterCount)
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
	defer eng.Close()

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
	for _, m := range eng.Snapshot().Messages {
		if strings.Contains(m.Text, "陈旧旧引擎晚到回复") {
			t.Fatalf("stale late callback leaked into HistoryLog: %+v", m)
		}
	}
	if eng.Snapshot().Config.Harness.Kind != model.HarnessCodex {
		t.Fatalf("stale callback clobbered harness config: %q", eng.Snapshot().Config.Harness.Kind)
	}
	if !eng.Snapshot().Segment.NeedsRotation {
		t.Fatal("expected NeedsRotation=true preserved after stale turn unwind")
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
