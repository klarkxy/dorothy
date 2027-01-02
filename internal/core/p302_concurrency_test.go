package core

import (
	"context"
	"errors"
	"fmt"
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

// --- Controllable Blocking Mock ACP Driver for P3-02 / V3-02 (D146, D158) ---

type p302TurnBehavior struct {
	blockCh         <-chan struct{} // when non-nil, Prompt blocks until closed or ctx cancelled
	emitToolStart   bool            // emits TurnEventToolStart to advance segment into TurnPhaseConstructing
	emitTextDelta   string          // optional streaming delta emitted before blocking (for debounce tests)
	replyText       string
	returnErr       error
	killOnPromptErr bool // simulates unexpected subprocess exit (!Alive())
}

type p302BlockingDriverSpec struct {
	mu             sync.Mutex
	sessSeq        atomic.Int32
	runnerCount    atomic.Int32
	aliveRunners   atomic.Int32
	activePrompts  atomic.Int32
	peakPrompts    atomic.Int32
	totalPrompts   atomic.Int32
	restoreCalls   atomic.Int32
	canResume      bool
	canLoad        bool
	behaviors      map[string]p302TurnBehavior // keyed by prompt substring token
	enteredChByKey map[string]chan struct{}
	promptsByKey   map[string]int
	sessionIDsSeen map[string]int
	defaultReply   string
}

func newP302BlockingDriverSpec() *p302BlockingDriverSpec {
	return &p302BlockingDriverSpec{
		canResume:      true,
		canLoad:        true,
		behaviors:      make(map[string]p302TurnBehavior),
		enteredChByKey: make(map[string]chan struct{}),
		promptsByKey:   make(map[string]int),
		sessionIDsSeen: make(map[string]int),
		defaultReply:   "mock-p302-ok",
	}
}

func (s *p302BlockingDriverSpec) setBehavior(token string, b p302TurnBehavior) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behaviors[token] = b
	ch := make(chan struct{})
	s.enteredChByKey[token] = ch
	return ch
}

func (s *p302BlockingDriverSpec) clearBehavior(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.behaviors, token)
	delete(s.enteredChByKey, token)
}

func (s *p302BlockingDriverSpec) promptCountForToken(token string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.promptsByKey[token]
}

func (s *p302BlockingDriverSpec) newRunner() acpclient.SessionRunner {
	return &p302BlockingRunner{spec: s}
}

type p302BlockingRunner struct {
	spec  *p302BlockingDriverSpec
	mu    sync.RWMutex
	alive atomic.Bool
	opts  acpclient.StartOptions
	meta  acpclient.ProbeResult
}

var (
	_ acpclient.SessionRunner           = (*p302BlockingRunner)(nil)
	_ acpclient.SessionMetadataProvider = (*p302BlockingRunner)(nil)
)

func (r *p302BlockingRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	r.mu.Lock()
	r.opts = opts
	r.meta = acpclient.ProbeResult{
		CurrentModel:        firstNonEmptyString(opts.Config.Model, "mock-p302-model"),
		CurrentEffort:       firstNonEmptyString(opts.Config.Effort, "low"),
		LoginEnvFingerprint: "mock-p302-fp-" + string(opts.Config.Kind),
	}
	r.mu.Unlock()
	if r.alive.CompareAndSwap(false, true) {
		r.spec.runnerCount.Add(1)
		r.spec.aliveRunners.Add(1)
	}
	return nil
}

func (r *p302BlockingRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	r.mu.Lock()
	if strings.TrimSpace(modelID) != "" {
		r.meta.CurrentModel = strings.TrimSpace(modelID)
	}
	if strings.TrimSpace(effort) != "" {
		r.meta.CurrentEffort = strings.TrimSpace(effort)
	}
	kind := r.opts.Config.Kind
	r.mu.Unlock()
	sid := fmt.Sprintf("acp-p302-%s-%04d", kind, r.spec.sessSeq.Add(1))
	return sid, nil
}

func (r *p302BlockingRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	r.spec.restoreCalls.Add(1)
	return acpclient.RestoreMethodResume, nil
}

func (r *p302BlockingRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	cur := r.spec.activePrompts.Add(1)
	for {
		prev := r.spec.peakPrompts.Load()
		if cur <= prev || r.spec.peakPrompts.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer r.spec.activePrompts.Add(-1)
	r.spec.totalPrompts.Add(1)

	var matchedKey string
	var beh p302TurnBehavior
	var enteredCh chan struct{}

	r.spec.mu.Lock()
	r.spec.sessionIDsSeen[sessionID]++
	bestIdx := -1
	for tok, b := range r.spec.behaviors {
		idx := strings.LastIndex(text, tok)
		if idx < 0 {
			continue
		}
		if idx > bestIdx ||
			(idx == bestIdx && len(tok) > len(matchedKey)) ||
			(idx == bestIdx && len(tok) == len(matchedKey) && tok < matchedKey) {
			bestIdx = idx
			matchedKey = tok
			beh = b
		}
	}
	if matchedKey != "" {
		r.spec.promptsByKey[matchedKey]++
		enteredCh = r.spec.enteredChByKey[matchedKey]
	}
	defaultReply := r.spec.defaultReply
	r.spec.mu.Unlock()

	if beh.emitToolStart && onEvent != nil {
		onEvent(model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "tc-p302",
			ToolTitle:  "mock-construct-tool",
			ToolKind:   "execute",
			ToolStatus: "in_progress",
		})
	}
	if beh.emitTextDelta != "" && onEvent != nil {
		onEvent(model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: beh.emitTextDelta,
		})
	}

	if enteredCh != nil {
		select {
		case <-enteredCh:
		default:
			close(enteredCh)
		}
	}

	if beh.blockCh != nil {
		select {
		case <-beh.blockCh:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if beh.returnErr != nil {
		if beh.killOnPromptErr {
			r.markDead()
		}
		return "", beh.returnErr
	}

	reply := beh.replyText
	if reply == "" {
		if matchedKey != "" {
			reply = fmt.Sprintf("done:%s:%s", matchedKey, sessionID)
		} else {
			reply = fmt.Sprintf("%s:%s", defaultReply, sessionID)
		}
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: reply,
		})
	}
	return "end_turn", nil
}

func (r *p302BlockingRunner) Cancel(ctx context.Context, sessionID string) error {
	return nil
}

func (r *p302BlockingRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{
		ProtocolVersion: 1,
		AgentName:       "p302-mock",
		CanResume:       r.spec.canResume,
		CanLoad:         r.spec.canLoad,
	}
}

func (r *p302BlockingRunner) Alive() bool {
	return r.alive.Load()
}

func (r *p302BlockingRunner) markDead() {
	if r.alive.CompareAndSwap(true, false) {
		r.spec.aliveRunners.Add(-1)
	}
}

func (r *p302BlockingRunner) Close() error {
	r.markDead()
	return nil
}

func (r *p302BlockingRunner) SessionMetadata() acpclient.ProbeResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.meta
}

func startP302TestEngine(t *testing.T, spec *p302BlockingDriverSpec, clk *controllableClock) *Engine {
	t.Helper()
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Harness = model.HarnessConfig{
		Kind:   model.HarnessClaude,
		Model:  "claude-sonnet-4",
		Effort: "low",
	}
	cfg.Dream.Enabled = true
	cfg.Dream.IdleMinutes = 0
	cfg.IdleReapMinutes = 15
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		string(model.HarnessClaude): {
			HarnessID:              string(model.HarnessClaude),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: true,
		},
		string(model.HarnessCodex): {
			HarnessID:              string(model.HarnessCodex),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: true,
		},
	}

	opts := EngineOptions{
		Config:            cfg,
		NewACPClient:      spec.newRunner,
		SchedulerInterval: time.Hour, // driven deterministically in tests
	}
	if clk != nil {
		opts.Now = clk.Now
	}

	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func forkBackgroundTaskSegment(t *testing.T, eng *Engine, name string, harness model.HarnessKind, modelName string) model.SegmentNode {
	t.Helper()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}
	wsDir := filepath.Join(t.TempDir(), name)
	resp, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		BranchRef:    "task/" + name,
		Role:         model.SegmentRoleTask,
		WorkspaceDir: wsDir,
		TaskID:       "task-" + name,
		Harness:      harness,
		Model:        modelName,
		Brief:        "background task " + name,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant(%s): %v", name, execErr)
	}
	return resp.Segment
}

func waitForSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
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

func assertZeroSlotLeaks(t *testing.T, eng *Engine) {
	t.Helper()
	snap := eng.ConcurrencySnapshot()
	if snap.TotalActiveTurns != 0 || snap.ForegroundActive != 0 || snap.BackgroundActive != 0 {
		t.Fatalf("expected 0 active turns after drain, got fg=%d bg=%d total=%d active=%+v",
			snap.ForegroundActive, snap.BackgroundActive, snap.TotalActiveTurns, snap.ActiveTurns)
	}
	if snap.QueuedCount != 0 {
		t.Fatalf("expected 0 queued turns after drain, got %d (%+v)", snap.QueuedCount, snap.QueuedTurns)
	}
	if snap.Metrics.TotalAcquired != snap.Metrics.TotalReleased {
		t.Fatalf("slot leak detected: acquired=%d != released=%d",
			snap.Metrics.TotalAcquired, snap.Metrics.TotalReleased)
	}
	sumReleased := snap.Metrics.ReleasedBySuccess +
		snap.Metrics.ReleasedByError +
		snap.Metrics.ReleasedByCancelled +
		snap.Metrics.ReleasedByProcessExit
	if sumReleased != snap.Metrics.TotalReleased {
		t.Fatalf("release accounting mismatch: total=%d sum=%d (ok=%d err=%d cancel=%d exit=%d)",
			snap.Metrics.TotalReleased, sumReleased,
			snap.Metrics.ReleasedBySuccess, snap.Metrics.ReleasedByError,
			snap.Metrics.ReleasedByCancelled, snap.Metrics.ReleasedByProcessExit)
	}
}

// TestP302_V3_02_TwoBackgroundOneQueuedForegroundImmediateReminderAndCancel covers the primary
// V3-02 acceptance scenario end-to-end:
//   - 2 blocking mock background turns execute concurrently (bg 2/2)
//   - 3rd background turn is queued explicitly with background_slots_full
//   - Main foreground master chat starts and responds immediately using reserved foreground slot
//   - Deterministic reminder fires immediately without waiting on inference
//   - Cancelling the 3rd queued background item prevents spurious launch after slots free up
//   - Records peak concurrency, foreground first response, resident process counts, and D158 待实测 boundary
func TestP302_V3_02_TwoBackgroundOneQueuedForegroundImmediateReminderAndCancel(t *testing.T) {
	clk := newControllableClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, clk)

	b1Seg := forkBackgroundTaskSegment(t, eng, "v302-b1", model.HarnessClaude, "claude-sonnet-4")
	b2Seg := forkBackgroundTaskSegment(t, eng, "v302-b2", model.HarnessClaude, "claude-sonnet-4")
	b3Seg := forkBackgroundTaskSegment(t, eng, "v302-b3", model.HarnessClaude, "claude-sonnet-4")

	b1Unblock := make(chan struct{})
	b2Unblock := make(chan struct{})
	b1Entered := spec.setBehavior("TOKEN_B1", p302TurnBehavior{blockCh: b1Unblock, replyText: "b1-finished"})
	b2Entered := spec.setBehavior("TOKEN_B2", p302TurnBehavior{blockCh: b2Unblock, replyText: "b2-finished"})
	spec.setBehavior("TOKEN_B3", p302TurnBehavior{replyText: "b3-must-never-run"})
	spec.setBehavior("TOKEN_MAIN_CHAT", p302TurnBehavior{replyText: "main-foreground-instant-reply"})

	// Launch B1 and B2 -> both run concurrently and fill 2/2 background slots.
	h1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		QueueID:   "q-b1",
		SegmentID: b1Seg.SegmentID,
		Prompt:    "run TOKEN_B1",
	})
	if err != nil {
		t.Fatalf("submit B1: %v", err)
	}
	h2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		QueueID:   "q-b2",
		SegmentID: b2Seg.SegmentID,
		Prompt:    "run TOKEN_B2",
	})
	if err != nil {
		t.Fatalf("submit B2: %v", err)
	}
	waitForSignal(t, b1Entered, "B1 prompt entered")
	waitForSignal(t, b2Entered, "B2 prompt entered")

	// Enqueue B3 -> must queue explicitly with WaitReasonBackgroundSlotsFull.
	var b3QueuedInfo QueuedTurnInfo
	var b3QueuedCalled atomic.Bool
	h3, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		QueueID:   "q-b3",
		SegmentID: b3Seg.SegmentID,
		Prompt:    "run TOKEN_B3",
		OnQueued: func(info QueuedTurnInfo) {
			b3QueuedInfo = info
			b3QueuedCalled.Store(true)
		},
	})
	if err != nil {
		t.Fatalf("submit B3: %v", err)
	}
	if !b3QueuedCalled.Load() {
		t.Fatal("expected B3 OnQueued callback to fire when 2/2 background slots are occupied")
	}
	if b3QueuedInfo.WaitReason != WaitReasonBackgroundSlotsFull {
		t.Fatalf("expected B3 wait_reason=%q, got %q (%s)", WaitReasonBackgroundSlotsFull, b3QueuedInfo.WaitReason, b3QueuedInfo.WaitDetail)
	}
	if !slices.Contains(b3QueuedInfo.BlockingSegmentIDs, b1Seg.SegmentID) || !slices.Contains(b3QueuedInfo.BlockingSegmentIDs, b2Seg.SegmentID) {
		t.Fatalf("expected B3 blockers to list B1 and B2, got %v", b3QueuedInfo.BlockingSegmentIDs)
	}

	snapMid := eng.ConcurrencySnapshot()
	if snapMid.BackgroundActive != 2 || snapMid.ForegroundActive != 0 || snapMid.QueuedCount != 1 {
		t.Fatalf("unexpected mid-load snapshot: fg=%d bg=%d queued=%d",
			snapMid.ForegroundActive, snapMid.BackgroundActive, snapMid.QueuedCount)
	}
	if spec.promptCountForToken("TOKEN_B3") != 0 {
		t.Fatalf("B3 must not have started while queued")
	}

	// Subscribe to events to verify main foreground reply AND deterministic reminder delivery.
	events, unsub := eng.Subscribe()
	defer unsub()

	// 1) Main foreground chat starts immediately via CmdSendMessage (deliverTurn) while B1 & B2 remain blocked!
	fgStart := time.Now()
	if err := eng.Send(model.Command{
		Kind: model.CmdSendMessage,
		Text: "hello dot TOKEN_MAIN_CHAT",
	}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}

	gotMainReply := false
	deadline := time.After(5 * time.Second)
	for !gotMainReply {
		select {
		case ev := <-events:
			if ev.Kind == model.EventMessageAdded && ev.Message != nil &&
				ev.Message.Speaker == model.SpeakerDot &&
				strings.Contains(ev.Message.Text, "main-foreground-instant-reply") {
				gotMainReply = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for main foreground reply while 2 background turns were blocked; snapshot=%+v", eng.ConcurrencySnapshot())
		}
	}
	fgElapsed := time.Since(fgStart)

	// Confirm B1 & B2 are STILL actively blocked and distinct ACP sessions were used.
	if spec.activePrompts.Load() != 2 {
		t.Fatalf("expected B1 and B2 to still be actively blocked (2), got %d", spec.activePrompts.Load())
	}
	if eng.SegmentACPSessionID(b1Seg.SegmentID) == eng.SegmentACPSessionID(b2Seg.SegmentID) {
		t.Fatalf("concurrent background segments must never share ACPSessionID")
	}

	// 2) Deterministic reminder (NeedsInference=false) fires immediately with ZERO inference wait!
	promptsBeforeRem := spec.totalPrompts.Load()
	fireAt := clk.Now().Add(30 * time.Second)
	if err := eng.Send(model.Command{
		Kind:           model.CmdAddReminder,
		Text:           "喝水提醒 V3-02",
		FireAt:         &fireAt,
		NeedsInference: false,
	}); err != nil {
		t.Fatalf("CmdAddReminder: %v", err)
	}
	clk.Advance(time.Minute)
	eng.checkDueReminders(context.Background(), clk.Now())

	gotReminderNotif := false
	remDeadline := time.After(3 * time.Second)
	for !gotReminderNotif {
		select {
		case ev := <-events:
			if ev.Kind == model.EventReminderNotification && ev.Reminder != nil && ev.Reminder.Text == "喝水提醒 V3-02" {
				gotReminderNotif = true
			}
		case <-remDeadline:
			t.Fatal("timed out waiting for deterministic reminder notification while background turns were blocked")
		}
	}
	if spec.totalPrompts.Load() != promptsBeforeRem {
		t.Fatalf("deterministic reminder unexpectedly triggered model inference: before=%d after=%d",
			promptsBeforeRem, spec.totalPrompts.Load())
	}

	// 3) Cancel queued B3 BEFORE unblocking B1/B2 -> B3 must NEVER launch spuriously.
	if !eng.CancelQueuedTurn(h3.QueueID()) {
		t.Fatal("expected CancelQueuedTurn(q-b3) to return true")
	}
	if _, b3Err := h3.Wait(context.Background()); !errors.Is(b3Err, ErrTurnQueueCancelled) {
		t.Fatalf("expected B3 wait error ErrTurnQueueCancelled, got %v", b3Err)
	}

	// Unblock B1 and B2 -> both finish cleanly; B3 never launches.
	close(b1Unblock)
	close(b2Unblock)
	if msg1, err := h1.Wait(context.Background()); err != nil || !strings.Contains(msg1.Text, "b1-finished") {
		t.Fatalf("B1 wait failed: msg=%+v err=%v", msg1, err)
	}
	if msg2, err := h2.Wait(context.Background()); err != nil || !strings.Contains(msg2.Text, "b2-finished") {
		t.Fatalf("B2 wait failed: msg=%+v err=%v", msg2, err)
	}
	if spec.promptCountForToken("TOKEN_B3") != 0 {
		t.Fatalf("cancelled queued item B3 launched spuriously! prompts=%d", spec.promptCountForToken("TOKEN_B3"))
	}

	finalSnap := eng.ConcurrencySnapshot()
	if finalSnap.Metrics.PeakTotalActiveTurns < 3 {
		t.Fatalf("expected PeakTotalActiveTurns >= 3 (2 bg + 1 fg), got %d", finalSnap.Metrics.PeakTotalActiveTurns)
	}
	if finalSnap.Metrics.PeakBackgroundActiveTurns < 2 {
		t.Fatalf("expected PeakBackgroundActiveTurns >= 2, got %d", finalSnap.Metrics.PeakBackgroundActiveTurns)
	}
	if finalSnap.Metrics.QueuedCancelledBeforeRun != 1 {
		t.Fatalf("expected QueuedCancelledBeforeRun == 1, got %d", finalSnap.Metrics.QueuedCancelledBeforeRun)
	}
	if finalSnap.Metrics.ReleasedByProcessExit != 0 || finalSnap.Metrics.ReleasedByError != 0 {
		t.Fatalf("expected 0 error/process_exit releases on clean V3-02 run, got err=%d exit=%d",
			finalSnap.Metrics.ReleasedByError, finalSnap.Metrics.ReleasedByProcessExit)
	}
	if finalSnap.Metrics.ReleasedBySuccess != finalSnap.Metrics.TotalReleased {
		t.Fatalf("expected all completed V3-02 turns counted as ReleasedBySuccess (%d != %d)",
			finalSnap.Metrics.ReleasedBySuccess, finalSnap.Metrics.TotalReleased)
	}
	if finalSnap.Boundary.VerificationMode != P301MockVerificationMode ||
		finalSnap.Boundary.RealCapacityAndPerfStatus != P302PendingRealCapacityStatus {
		t.Fatalf("expected D158 boundary note (%s / %s), got %+v",
			P301MockVerificationMode, P302PendingRealCapacityStatus, finalSnap.Boundary)
	}
	assertZeroSlotLeaks(t, eng)

	t.Logf("V3-02 evidence (mock_acp_local_only, real capacity=%s): peak_total_turns=%d peak_bg=%d peak_fg=%d fg_first_resp_elapsed=%v peak_resident_procs=%d total_acquired=%d total_released=%d",
		finalSnap.Boundary.RealCapacityAndPerfStatus,
		finalSnap.Metrics.PeakTotalActiveTurns,
		finalSnap.Metrics.PeakBackgroundActiveTurns,
		finalSnap.Metrics.PeakForegroundActiveTurns,
		fgElapsed,
		finalSnap.Metrics.PeakResidentProcesses,
		finalSnap.Metrics.TotalAcquired,
		finalSnap.Metrics.TotalReleased,
	)
}

// TestP302_D163_ForegroundConstructingPreemptDemotesToBackgroundAndS2RespondsImmediately verifies
// the D163 + D146 full-load passive preemption path:
//   - B1 & B2 occupy 2/2 background slots, B3 is queued
//   - Foreground S1 (HEAD(main)) enters TurnPhaseConstructing (running tools)
//   - Master interrupts -> S1 smoothly demotes to background draining (bg 3/2) WITHOUT cancelling S1
//   - Newly forked S2 (HEAD(main)) immediately acquires the reserved foreground slot with zero waiting
//   - B3 stays queued in WaitReasonBackgroundDraining until S1 drains and a background slot opens
func TestP302_D163_ForegroundConstructingPreemptDemotesToBackgroundAndS2RespondsImmediately(t *testing.T) {
	clk := newControllableClock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, clk)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	b1Seg := forkBackgroundTaskSegment(t, eng, "d163-b1", model.HarnessClaude, "claude-sonnet-4")
	b2Seg := forkBackgroundTaskSegment(t, eng, "d163-b2", model.HarnessClaude, "claude-sonnet-4")
	b3Seg := forkBackgroundTaskSegment(t, eng, "d163-b3", model.HarnessClaude, "claude-sonnet-4")

	b1Unblock := make(chan struct{})
	b2Unblock := make(chan struct{})
	s1Unblock := make(chan struct{})
	b1Entered := spec.setBehavior("D163_B1", p302TurnBehavior{blockCh: b1Unblock, replyText: "b1-done"})
	b2Entered := spec.setBehavior("D163_B2", p302TurnBehavior{blockCh: b2Unblock, replyText: "b2-done"})
	b3Entered := spec.setBehavior("D163_B3", p302TurnBehavior{replyText: "b3-done"})
	s1Entered := spec.setBehavior("D163_S1_CONSTRUCT", p302TurnBehavior{
		blockCh:       s1Unblock,
		emitToolStart: true,
		replyText:     "s1-background-finish",
	})
	spec.setBehavior("D163_S2_INTERRUPT", p302TurnBehavior{replyText: "s2-instant-fg-reply"})

	hB1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1Seg.SegmentID, Prompt: "D163_B1"})
	if err != nil {
		t.Fatalf("submit B1: %v", err)
	}
	hB2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b2Seg.SegmentID, Prompt: "D163_B2"})
	if err != nil {
		t.Fatalf("submit B2: %v", err)
	}
	waitForSignal(t, b1Entered, "B1 entered")
	waitForSignal(t, b2Entered, "B2 entered")

	hB3, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b3Seg.SegmentID, Prompt: "D163_B3"})
	if err != nil {
		t.Fatalf("submit B3: %v", err)
	}

	// Start S1 foreground construction turn (acquires reserved foreground slot 1/1 while bg is 2/2).
	hS1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: mainNode.SegmentID,
		Prompt:    "D163_S1_CONSTRUCT",
	})
	if err != nil {
		t.Fatalf("submit S1: %v", err)
	}
	waitForSignal(t, s1Entered, "S1 entered")
	waitUntil(t, 3*time.Second, "S1 in TurnPhaseConstructing", func() bool {
		return eng.getSegmentTurnPhase(mainNode.SegmentID) == model.TurnPhaseConstructing
	})

	// Master interrupts constructing S1 -> atomic passive preemptive fork S1 -> background draining, S2 -> HEAD(main).
	msgResp, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "master interrupt: quick question D163_S2_INTERRUPT",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage interrupt: %v", execErr)
	}
	if !msgResp.Preempted || msgResp.DemotedSegmentID != mainNode.SegmentID || msgResp.NewForegroundSegmentID == "" {
		t.Fatalf("expected passive preemption S1->S2, got %+v", msgResp)
	}
	s2ID := msgResp.NewForegroundSegmentID

	// Verify S1 smoothly moved to background draining (bg 3/2, fg 0/1) WITHOUT cancelling S1,
	// and B3 now reports WaitReasonBackgroundDraining.
	snapDraining := eng.ConcurrencySnapshot()
	if snapDraining.ForegroundActive != 0 {
		t.Fatalf("expected foreground slot immediately freed (0) after S1 demotion, got %d", snapDraining.ForegroundActive)
	}
	if snapDraining.BackgroundActive != 3 || !snapDraining.BackgroundDraining {
		t.Fatalf("expected background draining 3/2, got bg=%d draining=%v", snapDraining.BackgroundActive, snapDraining.BackgroundDraining)
	}
	if snapDraining.Metrics.ForegroundDemotions != 1 {
		t.Fatalf("expected ForegroundDemotions==1, got %d", snapDraining.Metrics.ForegroundDemotions)
	}
	if snapDraining.QueuedCount != 1 || snapDraining.QueuedTurns[0].WaitReason != WaitReasonBackgroundDraining {
		t.Fatalf("expected B3 queued with %q, got %+v", WaitReasonBackgroundDraining, snapDraining.QueuedTurns)
	}

	// Verify S2 contains the read-only in-flight notice referencing S1.
	s2View, vErr := eng.ViewSegment(owner, s2ID)
	if vErr != nil {
		t.Fatalf("ViewSegment(S2): %v", vErr)
	}
	hasNotice := false
	for _, m := range s2View.Messages {
		if m.Speaker == model.SpeakerSystem && strings.Contains(m.Text, mainNode.SegmentID) {
			hasNotice = true
			break
		}
	}
	if !hasNotice {
		t.Fatalf("expected read-only background-in-flight notice for S1 on S2, msgs=%+v", s2View.Messages)
	}

	// Immediately execute S2 on reserved foreground slot -> MUST succeed with ZERO waiting while S1, B1, B2 stay blocked!
	s2Reply, s2Err := eng.ExecuteSegmentTurn(context.Background(), s2ID, "D163_S2_INTERRUPT")
	if s2Err != nil {
		t.Fatalf("S2 foreground turn failed: %v", s2Err)
	}
	if !strings.Contains(s2Reply.Text, "s2-instant-fg-reply") {
		t.Fatalf("unexpected S2 reply: %q", s2Reply.Text)
	}
	if eng.SegmentACPSessionID(s2ID) == eng.SegmentACPSessionID(mainNode.SegmentID) {
		t.Fatalf("S2 and demoted S1 must have distinct ACPSessionIDs")
	}
	if spec.promptCountForToken("D163_B3") != 0 {
		t.Fatalf("B3 must remain blocked during draining while S1, B1, B2 are still running")
	}

	// Unblock S1 -> background drops from 3/2 to 2/2 (no longer draining), B3 still waits on B1 & B2.
	close(s1Unblock)
	if s1Msg, err := hS1.Wait(context.Background()); err != nil || !strings.Contains(s1Msg.Text, "s1-background-finish") {
		t.Fatalf("demoted S1 should finish cleanly in background, got msg=%+v err=%v", s1Msg, err)
	}
	waitUntil(t, 3*time.Second, "draining cleared to 2/2", func() bool {
		s := eng.ConcurrencySnapshot()
		return s.BackgroundActive == 2 && !s.BackgroundDraining
	})
	if spec.promptCountForToken("D163_B3") != 0 {
		t.Fatalf("B3 should still wait while B1 and B2 hold 2/2 background slots")
	}

	// Unblock B1 -> B3 starts and finishes!
	close(b1Unblock)
	if _, err := hB1.Wait(context.Background()); err != nil {
		t.Fatalf("B1 wait: %v", err)
	}
	waitForSignal(t, b3Entered, "B3 dispatched after B1 released")
	if b3Msg, err := hB3.Wait(context.Background()); err != nil || !strings.Contains(b3Msg.Text, "b3-done") {
		t.Fatalf("B3 wait: msg=%+v err=%v", b3Msg, err)
	}

	close(b2Unblock)
	if _, err := hB2.Wait(context.Background()); err != nil {
		t.Fatalf("B2 wait: %v", err)
	}

	finalSnap := eng.ConcurrencySnapshot()
	if finalSnap.Metrics.PeakTotalActiveTurns < 4 || finalSnap.Metrics.PeakBackgroundActiveTurns < 3 {
		t.Fatalf("expected peak total>=4 and peak bg>=3 during D163 draining, got %+v", finalSnap.Metrics)
	}
	assertZeroSlotLeaks(t, eng)
}

// TestP302_NonHumanEventsNeverPreemptForegroundSlot verifies D163 / V3-02:
// background completions, reminders, reflexes, tool callbacks, merge records, and dreams
// NEVER preempt or acquire the reserved foreground interactive slot; and pure-text streaming
// debounce cancels in-place without passive-forking or leaking foreground capacity.
func TestP302_NonHumanEventsNeverPreemptForegroundSlot(t *testing.T) {
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, nil)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}

	// 1. Every non-human event source is rejected from TurnSlotForeground.
	nonHumanCases := []struct {
		role   model.WakeupRole
		source string
	}{
		{model.WakeupRoleNonHuman, "background_completion"},
		{model.WakeupRoleNonHuman, "reminder"},
		{model.WakeupRoleNonHuman, "reflex"},
		{model.WakeupRoleNonHuman, "tool_callback"},
		{model.WakeupRoleNonHuman, "dream"},
		{model.WakeupRoleNonHuman, "merge"},
		// Even a forged WakeupRoleMaster tagged with a non-human event source is rejected.
		{model.WakeupRoleMaster, "reminder"},
		{model.WakeupRoleMaster, "background_completion"},
		{model.WakeupRoleMaster, "reflex"},
		{model.WakeupRoleMaster, "tool_callback"},
	}
	for _, tc := range nonHumanCases {
		_, acqErr := eng.Concurrency().AcquireTurnSlot(context.Background(), TurnAcquireRequest{
			SegmentID:   mainNode.SegmentID,
			BranchRef:   "main",
			Harness:     model.HarnessClaude,
			SlotClass:   TurnSlotForeground,
			WakeupRole:  tc.role,
			EventSource: tc.source,
			AllowQueue:  true,
		})
		if !errors.Is(acqErr, ErrForegroundPreemptDenied) {
			t.Fatalf("expected ErrForegroundPreemptDenied for role=%q source=%q, got %v", tc.role, tc.source, acqErr)
		}
	}

	// 2. While S1 is constructing, non-human SendSegmentMessage NEVER triggers passive preemption.
	s1Unblock := make(chan struct{})
	s1Entered := spec.setBehavior("NH_S1_CONSTRUCT", p302TurnBehavior{
		blockCh:       s1Unblock,
		emitToolStart: true,
		replyText:     "s1-done",
	})
	hS1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: mainNode.SegmentID,
		Prompt:    "NH_S1_CONSTRUCT",
	})
	if err != nil {
		t.Fatalf("submit S1: %v", err)
	}
	waitForSignal(t, s1Entered, "S1 entered")
	waitUntil(t, 3*time.Second, "S1 constructing", func() bool {
		return eng.getSegmentTurnPhase(mainNode.SegmentID) == model.TurnPhaseConstructing
	})

	sysResp, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef:  "main",
		Speaker:    model.SpeakerSystem,
		WakeupRole: model.WakeupRoleNonHuman,
		Text:       "background task completion callback",
	})
	if execErr != nil {
		t.Fatalf("system SendSegmentMessage: %v", execErr)
	}
	if sysResp.Preempted || sysResp.Branch.HeadSegmentID != mainNode.SegmentID {
		t.Fatalf("non-human message must NEVER preempt foreground head, got %+v", sysResp)
	}
	close(s1Unblock)
	if _, err := hS1.Wait(context.Background()); err != nil {
		t.Fatalf("S1 wait: %v", err)
	}

	// 3. Pure-text streaming debounce cancels in-place without passive-forking or leaking foreground slot.
	debUnblock := make(chan struct{})
	debEntered := spec.setBehavior("NH_S1_DEBOUNCE", p302TurnBehavior{
		blockCh:       debUnblock,
		emitToolStart: false,
		emitTextDelta: "hi", // < 256 runes -> stays in TurnPhaseStreamingDebounce
	})
	hDeb, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: mainNode.SegmentID,
		Prompt:    "NH_S1_DEBOUNCE",
	})
	if err != nil {
		t.Fatalf("submit debounce turn: %v", err)
	}
	waitForSignal(t, debEntered, "debounce turn entered")
	waitUntil(t, 3*time.Second, "S1 in streaming_debounce", func() bool {
		return eng.getSegmentTurnPhase(mainNode.SegmentID) == model.TurnPhaseStreamingDebounce
	})

	debResp, debExecErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "wait add one more detail",
	})
	if debExecErr != nil {
		t.Fatalf("debounce master message: %v", debExecErr)
	}
	if debResp.Preempted || debResp.Branch.HeadSegmentID != mainNode.SegmentID {
		t.Fatalf("streaming_debounce must cancel in-place without passive fork, got %+v", debResp)
	}
	if _, debErr := hDeb.Wait(context.Background()); !errors.Is(debErr, context.Canceled) {
		t.Fatalf("expected cancelled debounce turn, got %v", debErr)
	}

	// Resend on the same foreground slot immediately succeeds with zero leaks.
	spec.setBehavior("NH_S1_RESEND", p302TurnBehavior{replyText: "resend-ok"})
	if msg, rErr := eng.ExecuteSegmentTurn(context.Background(), mainNode.SegmentID, "NH_S1_RESEND"); rErr != nil || !strings.Contains(msg.Text, "resend-ok") {
		t.Fatalf("resend after debounce failed: msg=%+v err=%v", msg, rErr)
	}

	snap := eng.ConcurrencySnapshot()
	if snap.Metrics.NonHumanPreemptBlocked < uint64(len(nonHumanCases)) {
		t.Fatalf("expected NonHumanPreemptBlocked >= %d, got %d", len(nonHumanCases), snap.Metrics.NonHumanPreemptBlocked)
	}
	assertZeroSlotLeaks(t, eng)
}

// TestP302_SingleSlotHarnessQueuingAndOrthogonalLocalCapacity verifies V3-02 harness tightening:
//   - Tightening HarnessClaude to 1 active turn distinguishes local capacity from harness cap:
//     a background task on HarnessCodex still runs concurrently, while any second turn on
//     HarnessClaude (including foreground) explicitly reports WaitReasonHarnessConcurrencyCap
//     with blocking segment ID and actionable steer --interrupt hint.
//   - When the single-slot harness frees up, queued foreground ALWAYS runs before queued background.
//   - Under D163 passive preemption on a single-slot harness, S2 is persisted and queued cleanly
//     rather than colliding or killing S1, and runs immediately once S1 is steered/finished.
func TestP302_SingleSlotHarnessQueuingAndOrthogonalLocalCapacity(t *testing.T) {
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, nil)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

	// Tighten claude to 1 active turn while local capacity remains fg=1, bg=2, and codex uncapped.
	eng.SetHarnessMaxActiveTurns(model.HarnessClaude, 1)

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	bClaude1 := forkBackgroundTaskSegment(t, eng, "cap-claude-1", model.HarnessClaude, "claude-sonnet-4")
	bClaude2 := forkBackgroundTaskSegment(t, eng, "cap-claude-2", model.HarnessClaude, "claude-sonnet-4")
	bCodex := forkBackgroundTaskSegment(t, eng, "cap-codex-1", model.HarnessCodex, "gpt-5-codex")

	b1Unblock := make(chan struct{})
	codexUnblock := make(chan struct{})
	b1Entered := spec.setBehavior("CAP_CLAUDE_B1", p302TurnBehavior{blockCh: b1Unblock, replyText: "claude-b1-done"})
	codexEntered := spec.setBehavior("CAP_CODEX_B1", p302TurnBehavior{blockCh: codexUnblock, replyText: "codex-b1-done"})

	var orderMu sync.Mutex
	var dispatchOrder []string
	recordOrder := func(name string) {
		orderMu.Lock()
		dispatchOrder = append(dispatchOrder, name)
		orderMu.Unlock()
	}

	fgUnblock := make(chan struct{})
	fgEntered := spec.setBehavior("CAP_CLAUDE_FG", p302TurnBehavior{blockCh: fgUnblock, replyText: "claude-fg-done"})
	b2Entered := spec.setBehavior("CAP_CLAUDE_B2", p302TurnBehavior{replyText: "claude-b2-done"})

	// Start B1 on claude (claude 1/1, bg 1/2).
	hB1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bClaude1.SegmentID,
		Prompt:    "CAP_CLAUDE_B1",
	})
	if err != nil {
		t.Fatalf("submit claude B1: %v", err)
	}
	waitForSignal(t, b1Entered, "claude B1 entered")

	// Start codex B1 -> MUST run concurrently because codex is not capped (bg 2/2, claude 1/1, codex 1/0).
	hCodex, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bCodex.SegmentID,
		Prompt:    "CAP_CODEX_B1",
	})
	if err != nil {
		t.Fatalf("submit codex B1: %v", err)
	}
	waitForSignal(t, codexEntered, "codex B1 entered concurrently with claude B1")

	// Enqueue background B2 on claude, then foreground S1 on claude -> BOTH queue on claude cap (1/1).
	hB2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bClaude2.SegmentID,
		Prompt:    "CAP_CLAUDE_B2",
		Priority:  PriorityUrgent,
	})
	if err != nil {
		t.Fatalf("submit claude B2: %v", err)
	}

	var fgQueuedInfo QueuedTurnInfo
	hFG, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: mainNode.SegmentID,
		Prompt:    "CAP_CLAUDE_FG",
		OnQueued: func(info QueuedTurnInfo) {
			fgQueuedInfo = info
		},
	})
	if err != nil {
		t.Fatalf("submit claude FG: %v", err)
	}

	if fgQueuedInfo.WaitReason != WaitReasonHarnessConcurrencyCap {
		t.Fatalf("expected foreground WaitReason=%q on single-slot harness, got %q (%s)",
			WaitReasonHarnessConcurrencyCap, fgQueuedInfo.WaitReason, fgQueuedInfo.WaitDetail)
	}
	if !slices.Contains(fgQueuedInfo.BlockingSegmentIDs, bClaude1.SegmentID) {
		t.Fatalf("expected blocking segment %q, got %v", bClaude1.SegmentID, fgQueuedInfo.BlockingSegmentIDs)
	}
	wantSteerHint := "dorothy segment steer --interrupt " + bClaude1.SegmentID
	if !slices.Contains(fgQueuedInfo.SuggestedActions, wantSteerHint) {
		t.Fatalf("expected suggested action %q, got %v", wantSteerHint, fgQueuedInfo.SuggestedActions)
	}

	// Verify RuntimeStatus.WaitingReason surfaces the clear single-slot harness queued status!
	st := eng.Snapshot().Status
	if !strings.Contains(st.WaitingReason, "claude") || !strings.Contains(st.WaitingReason, "1 active turn") {
		t.Fatalf("expected RuntimeStatus.WaitingReason to explain single-slot harness queuing, got %q", st.WaitingReason)
	}
	snap := eng.ConcurrencySnapshot()
	var claudeOcc *HarnessOccupancy
	for i := range snap.HarnessOccupancy {
		if snap.HarnessOccupancy[i].Harness == string(model.HarnessClaude) {
			claudeOcc = &snap.HarnessOccupancy[i]
			break
		}
	}
	if claudeOcc == nil || !claudeOcc.Saturated || claudeOcc.ActiveTurns != 1 || claudeOcc.MaxTurns != 1 || claudeOcc.QueuedTurns != 2 {
		t.Fatalf("unexpected claude HarnessOccupancy: %+v", claudeOcc)
	}

	// Release claude B1 -> foreground S1 MUST win claude BEFORE background B2!
	close(b1Unblock)
	if _, err := hB1.Wait(context.Background()); err != nil {
		t.Fatalf("claude B1 wait: %v", err)
	}
	waitForSignal(t, fgEntered, "foreground S1 wins single-slot harness first")
	recordOrder("foreground")
	if spec.promptCountForToken("CAP_CLAUDE_B2") != 0 {
		t.Fatal("background B2 must wait behind foreground S1 on single-slot harness")
	}

	close(fgUnblock)
	if _, err := hFG.Wait(context.Background()); err != nil {
		t.Fatalf("foreground S1 wait: %v", err)
	}
	close(codexUnblock)
	if _, err := hCodex.Wait(context.Background()); err != nil {
		t.Fatalf("codex B1 wait: %v", err)
	}
	waitForSignal(t, b2Entered, "background B2 runs after foreground finishes")
	recordOrder("background")
	if _, err := hB2.Wait(context.Background()); err != nil {
		t.Fatalf("claude B2 wait: %v", err)
	}
	if !slices.Equal(dispatchOrder, []string{"foreground", "background"}) {
		t.Fatalf("unexpected dispatch order on single-slot harness: %v", dispatchOrder)
	}

	// Part B: D163 passive preemption on single-slot harness -> S2 created & explicitly queued waiting on S1;
	// master interrupts S1 via SteerSegment(--interrupt) -> S1 cancels and S2 immediately proceeds!
	s1Block := make(chan struct{})
	s1ConstEntered := spec.setBehavior("CAP_S1_PREEMPT", p302TurnBehavior{
		blockCh:       s1Block,
		emitToolStart: true,
	})
	spec.setBehavior("CAP_S2_AFTER_STEER", p302TurnBehavior{replyText: "s2-after-interrupt-ok"})

	hS1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: mainNode.SegmentID,
		Prompt:    "CAP_S1_PREEMPT",
	})
	if err != nil {
		t.Fatalf("submit S1: %v", err)
	}
	waitForSignal(t, s1ConstEntered, "S1 constructing on single-slot claude")
	waitUntil(t, 3*time.Second, "S1 in TurnPhaseConstructing", func() bool {
		return eng.getSegmentTurnPhase(mainNode.SegmentID) == model.TurnPhaseConstructing
	})

	preResp, pErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "interrupt S1 on single-slot harness",
	})
	if pErr != nil || !preResp.Preempted {
		t.Fatalf("expected passive preempt on single-slot harness, got resp=%+v err=%v", preResp, pErr)
	}
	s2ID := preResp.NewForegroundSegmentID

	var s2Queued QueuedTurnInfo
	hS2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: s2ID,
		Prompt:    "CAP_S2_AFTER_STEER",
		OnQueued: func(info QueuedTurnInfo) {
			s2Queued = info
		},
	})
	if err != nil {
		t.Fatalf("submit S2: %v", err)
	}
	if s2Queued.WaitReason != WaitReasonHarnessConcurrencyCap || !slices.Contains(s2Queued.BlockingSegmentIDs, mainNode.SegmentID) {
		t.Fatalf("expected S2 queued waiting on demoted S1 (%s), got %+v", mainNode.SegmentID, s2Queued)
	}

	// Master issues hard steer --interrupt on demoted S1 -> releases claude slot so S2 proceeds immediately!
	steerResp, stErr := eng.SteerSegment(context.Background(), owner, model.SegmentSteerRequest{
		TargetSegmentID: mainNode.SegmentID,
		Text:            "stop current tool run now",
		Interrupt:       true,
	})
	if stErr != nil || !steerResp.CancelledInFlight {
		t.Fatalf("expected hard steer to cancel S1, got resp=%+v err=%v", steerResp, stErr)
	}
	if _, err := hS1.Wait(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected S1 cancelled after hard steer, got %v", err)
	}
	if s2Msg, err := hS2.Wait(context.Background()); err != nil || !strings.Contains(s2Msg.Text, "s2-after-interrupt-ok") {
		t.Fatalf("expected S2 to run immediately after S1 interrupt, got msg=%+v err=%v", s2Msg, err)
	}

	assertZeroSlotLeaks(t, eng)
}

// TestP302_PriorityAndWaitTimeAgingSchedulingAndDreamDeferral verifies:
//   - Higher-priority queued background tasks run ahead of lower-priority tasks
//   - Wait-time aging boosts older low-priority tasks so they never starve
//   - Dream passes (both TriggerDream and RunDreamOnSealedSegments) defer under active load
//     without launching any ACP runner or advancing the dream cursor, then succeed once idle
func TestP302_PriorityAndWaitTimeAgingSchedulingAndDreamDeferral(t *testing.T) {
	clk := newControllableClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, clk)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

	// Seed a sealed main-reachable segment so RunDreamOnSealedSegments has eligible work.
	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	if _, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "dream source message",
	}); execErr != nil {
		t.Fatalf("append main msg: %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), mainNode.SegmentID, "seed main"); err != nil {
		t.Fatalf("seed main turn: %v", err)
	}
	if _, sErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: mainNode.SegmentID,
		Summary:   "sealed for dream deferral test",
	}); sErr != nil {
		t.Fatalf("SealSegment: %v", sErr)
	}
	// Create fresh main head so main stays active while old mainNode is sealed & reachable.
	nextMainSegID, idErr := eng.store.NextSegmentID()
	if idErr != nil {
		t.Fatalf("NextSegmentID: %v", idErr)
	}
	if _, _, _, _, fErr := eng.store.AdvanceMainSegmentForRotationAtomic(mainNode.SegmentID, nextMainSegID, nil, model.SegmentNode{
		Harness:      model.HarnessClaude,
		Model:        "claude-sonnet-4",
		WorkspaceDir: eng.getConfig().WorkspaceDir,
	}); fErr != nil {
		t.Fatalf("advance main head: %v", fErr)
	}

	b1 := forkBackgroundTaskSegment(t, eng, "prio-b1", model.HarnessClaude, "claude-sonnet-4")
	b2 := forkBackgroundTaskSegment(t, eng, "prio-b2", model.HarnessClaude, "claude-sonnet-4")
	bLow := forkBackgroundTaskSegment(t, eng, "prio-low", model.HarnessClaude, "claude-sonnet-4")
	bHigh := forkBackgroundTaskSegment(t, eng, "prio-high", model.HarnessClaude, "claude-sonnet-4")
	bNormal := forkBackgroundTaskSegment(t, eng, "prio-norm", model.HarnessClaude, "claude-sonnet-4")
	bFresh := forkBackgroundTaskSegment(t, eng, "prio-fresh", model.HarnessClaude, "claude-sonnet-4")

	b1Unblock := make(chan struct{})
	b2Unblock := make(chan struct{})
	highUnblock := make(chan struct{})
	lowUnblock := make(chan struct{})

	b1Entered := spec.setBehavior("PRIO_B1", p302TurnBehavior{blockCh: b1Unblock})
	b2Entered := spec.setBehavior("PRIO_B2", p302TurnBehavior{blockCh: b2Unblock})
	highEntered := spec.setBehavior("PRIO_HIGH", p302TurnBehavior{blockCh: highUnblock})
	lowEntered := spec.setBehavior("PRIO_LOW", p302TurnBehavior{blockCh: lowUnblock})
	normEntered := spec.setBehavior("PRIO_NORM", p302TurnBehavior{})
	freshEntered := spec.setBehavior("PRIO_FRESH", p302TurnBehavior{})

	h1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1.SegmentID, Prompt: "PRIO_B1"})
	if err != nil {
		t.Fatalf("submit b1: %v", err)
	}
	h2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b2.SegmentID, Prompt: "PRIO_B2"})
	if err != nil {
		t.Fatalf("submit b2: %v", err)
	}
	waitForSignal(t, b1Entered, "b1 entered")
	waitForSignal(t, b2Entered, "b2 entered")

	// While background load is active: BOTH TriggerDream and RunDreamOnSealedSegments must defer!
	promptsBeforeDream := spec.totalPrompts.Load()
	dreamBefore, _ := eng.store.GetDreamState()
	if !eng.Concurrency().ShouldDeferDream() {
		t.Fatal("expected ShouldDeferDream() == true under active background load")
	}
	// Seed legacy history too so TriggerDream reaches the concurrency gate instead of no_history.
	if _, hErr := eng.history.Append(model.SpeakerMaster, "legacy history for dream", mainNode.SegmentID, ""); hErr != nil {
		t.Fatalf("append history: %v", hErr)
	}
	tdResp, tdErr := eng.TriggerDream(context.Background(), true)
	if tdErr != nil || tdResp.Triggered || tdResp.SkippedReason != "dream_deferred_under_load" {
		t.Fatalf("expected TriggerDream deferred under load, got resp=%+v err=%v", tdResp, tdErr)
	}
	segDreamResp, _, segDreamErr := eng.RunDreamOnSealedSegments(context.Background())
	if segDreamErr != nil || segDreamResp.Triggered || segDreamResp.SkippedReason != "dream_deferred_under_load" {
		t.Fatalf("expected RunDreamOnSealedSegments deferred under load, got resp=%+v err=%v", segDreamResp, segDreamErr)
	}
	if spec.totalPrompts.Load() != promptsBeforeDream {
		t.Fatalf("deferred dream must launch ZERO prompts: before=%d after=%d", promptsBeforeDream, spec.totalPrompts.Load())
	}
	dreamAfterDefer, _ := eng.store.GetDreamState()
	if len(dreamAfterDefer.DreamedSegmentIDs) != len(dreamBefore.DreamedSegmentIDs) {
		t.Fatalf("deferred dream must not advance DreamedSegmentIDs")
	}

	// Enqueue Low (10), Normal (50), High (80) at t=0.
	hLow, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: bLow.SegmentID, Prompt: "PRIO_LOW", Priority: PriorityLow})
	if err != nil {
		t.Fatalf("submit low: %v", err)
	}
	hNorm, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: bNormal.SegmentID, Prompt: "PRIO_NORM", Priority: PriorityNormal})
	if err != nil {
		t.Fatalf("submit norm: %v", err)
	}
	hHigh, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: bHigh.SegmentID, Prompt: "PRIO_HIGH", Priority: PriorityHigh})
	if err != nil {
		t.Fatalf("submit high: %v", err)
	}

	// Free slot 1 at t=0 -> High (80) MUST run before Normal (50) and Low (10)!
	close(b1Unblock)
	if _, err := h1.Wait(context.Background()); err != nil {
		t.Fatalf("b1 wait: %v", err)
	}
	waitForSignal(t, highEntered, "High priority dispatched first")
	if spec.promptCountForToken("PRIO_NORM") != 0 || spec.promptCountForToken("PRIO_LOW") != 0 {
		t.Fatal("Normal and Low must still be queued while High holds slot 1")
	}

	// Advance clock by 12 minutes -> Low (base 10) gains +72 aging boost (effective 82),
	// Normal (base 50) gains +72 (effective 122), and enqueue a fresh task with base 60 (effective 60).
	// Wait: let's cancel Normal or let Normal run next? Let's test Low beating Fresh (60) cleanly:
	// First cancel Normal so we directly pit aged Low (effective 82) vs brand-new Fresh (effective 60)!
	if !eng.CancelQueuedTurn(hNorm.QueueID()) {
		t.Fatal("expected Normal queued item to cancel cleanly")
	}
	_, _ = hNorm.Wait(context.Background())

	clk.Advance(12 * time.Minute)
	hFresh, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: bFresh.SegmentID, Prompt: "PRIO_FRESH", Priority: 60})
	if err != nil {
		t.Fatalf("submit fresh: %v", err)
	}

	// Verify ConcurrencySnapshot reflects aged effective priority for Low (> Fresh 60).
	snapAged := eng.ConcurrencySnapshot()
	if snapAged.QueuedCount != 2 {
		t.Fatalf("expected 2 queued items (Low + Fresh), got %d", snapAged.QueuedCount)
	}
	if snapAged.QueuedTurns[0].SegmentID != bLow.SegmentID || snapAged.QueuedTurns[0].EffectivePriority <= 60 {
		t.Fatalf("expected aged Low to lead queue with effective_priority > 60, got %+v", snapAged.QueuedTurns)
	}

	// Free slot 2 -> aged Low (effective 82) beats Fresh (effective 60)!
	close(b2Unblock)
	if _, err := h2.Wait(context.Background()); err != nil {
		t.Fatalf("b2 wait: %v", err)
	}
	waitForSignal(t, lowEntered, "aged Low dispatched before Fresh")
	if spec.promptCountForToken("PRIO_FRESH") != 0 {
		t.Fatal("Fresh (60) must wait behind aged Low (82)")
	}

	// Drain remaining tasks cleanly.
	close(highUnblock)
	close(lowUnblock)
	if _, err := hHigh.Wait(context.Background()); err != nil {
		t.Fatalf("high wait: %v", err)
	}
	if _, err := hLow.Wait(context.Background()); err != nil {
		t.Fatalf("low wait: %v", err)
	}
	waitForSignal(t, freshEntered, "Fresh dispatched once slot opens")
	if _, err := hFresh.Wait(context.Background()); err != nil {
		t.Fatalf("fresh wait: %v", err)
	}
	_ = normEntered

	// Now system is idle -> RunDreamOnSealedSegments succeeds and advances DreamedSegmentIDs!
	spec.setBehavior("dream", p302TurnBehavior{
		replyText: `{"cognitions":[],"agreement_notes":""}`,
	})
	// Match any dream prompt via defaultReply too.
	spec.mu.Lock()
	spec.defaultReply = `{"cognitions":[],"agreement_notes":""}`
	spec.mu.Unlock()

	snapBeforeDream := eng.ConcurrencySnapshot()
	okDreamResp, dreamSeg, okDreamErr := eng.RunDreamOnSealedSegments(context.Background())
	if okDreamErr != nil || !okDreamResp.Triggered || dreamSeg.Status != model.SegmentStatusSealed {
		t.Fatalf("expected dream to succeed when idle, got resp=%+v seg=%+v err=%v", okDreamResp, dreamSeg, okDreamErr)
	}
	if !slices.Contains(okDreamResp.State.DreamedSegmentIDs, mainNode.SegmentID) {
		t.Fatalf("expected DreamedSegmentIDs to include %q, got %v", mainNode.SegmentID, okDreamResp.State.DreamedSegmentIDs)
	}
	snapFinal := eng.ConcurrencySnapshot()
	if snapFinal.Metrics.DreamDeferredCount < 2 {
		t.Fatalf("expected DreamDeferredCount >= 2, got %d", snapFinal.Metrics.DreamDeferredCount)
	}
	if snapFinal.Metrics.ReleasedBySuccess != snapBeforeDream.Metrics.ReleasedBySuccess+1 {
		t.Fatalf("expected RunDreamOnSealedSegments to increment ReleasedBySuccess by 1 (before=%d after=%d)",
			snapBeforeDream.Metrics.ReleasedBySuccess, snapFinal.Metrics.ReleasedBySuccess)
	}
	if snapFinal.Metrics.ReleasedByProcessExit != 0 {
		t.Fatalf("expected 0 ReleasedByProcessExit on clean dream run, got %d", snapFinal.Metrics.ReleasedByProcessExit)
	}
	assertZeroSlotLeaks(t, eng)
}

// TestP302_IdleProcessResidencySeparatedFromActiveTurns verifies D146:
//   - Active turns and idle resident processes are tracked independently
//   - MaxIdleResidentProcesses never kills active in-flight turn processes
//   - Excess idle processes are evicted LRU-first while keeping persisted ACPSessionID intact for D39 restore
//   - Idle timeout reaping also evicts aged idle processes cleanly
func TestP302_IdleProcessResidencySeparatedFromActiveTurns(t *testing.T) {
	clk := newControllableClock(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC))
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, clk)

	// Set MaxIdleResidentProcesses = 1 while allowing 1 fg + 2 bg = 3 active turns!
	cfg := eng.ConcurrencyConfig()
	cfg.MaxIdleResidentProcesses = 1
	eng.SetConcurrencyConfig(cfg)

	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	b1 := forkBackgroundTaskSegment(t, eng, "res-b1", model.HarnessClaude, "claude-sonnet-4")
	b2 := forkBackgroundTaskSegment(t, eng, "res-b2", model.HarnessClaude, "claude-sonnet-4")

	fgUnblock := make(chan struct{})
	b1Unblock := make(chan struct{})
	b2Unblock := make(chan struct{})
	fgEntered := spec.setBehavior("RES_FG", p302TurnBehavior{blockCh: fgUnblock, replyText: "fg-ok"})
	b1Entered := spec.setBehavior("RES_B1", p302TurnBehavior{blockCh: b1Unblock, replyText: "b1-ok"})
	b2Entered := spec.setBehavior("RES_B2", p302TurnBehavior{blockCh: b2Unblock, replyText: "b2-ok"})

	hFG, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: mainNode.SegmentID, Prompt: "RES_FG"})
	if err != nil {
		t.Fatalf("submit fg: %v", err)
	}
	hB1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1.SegmentID, Prompt: "RES_B1"})
	if err != nil {
		t.Fatalf("submit b1: %v", err)
	}
	hB2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b2.SegmentID, Prompt: "RES_B2"})
	if err != nil {
		t.Fatalf("submit b2: %v", err)
	}
	waitForSignal(t, fgEntered, "fg entered")
	waitForSignal(t, b1Entered, "b1 entered")
	waitForSignal(t, b2Entered, "b2 entered")

	// All 3 processes are active: ActiveResidentProcesses == 3, IdleResidentProcesses == 0,
	// and enforcing idle residency limit (1) MUST NOT kill any active turn process!
	if reaped := eng.EnforceIdleResidentLimit(); reaped != 0 {
		t.Fatalf("must not reap active turn processes, reaped=%d", reaped)
	}
	snapActive := eng.ConcurrencySnapshot()
	if snapActive.TotalActiveTurns != 3 || snapActive.ActiveResidentProcesses != 3 || snapActive.IdleResidentProcesses != 0 {
		t.Fatalf("expected 3 active turns / 3 active procs / 0 idle procs, got %+v", snapActive)
	}

	// Finish B1 at t+1m, B2 at t+2m, FG at t+3m so idle LRU order is B1 (oldest), B2, FG (main head).
	clk.Advance(time.Minute)
	close(b1Unblock)
	if _, err := hB1.Wait(context.Background()); err != nil {
		t.Fatalf("b1 wait: %v", err)
	}
	b1Persisted, _, _ := eng.store.ResolveSegmentOrRef(b1.SegmentID)
	if b1Persisted.ACPSessionID == "" {
		t.Fatal("expected B1 ACPSessionID persisted before idle reap")
	}

	clk.Advance(time.Minute)
	close(b2Unblock)
	if _, err := hB2.Wait(context.Background()); err != nil {
		t.Fatalf("b2 wait: %v", err)
	}

	clk.Advance(time.Minute)
	close(fgUnblock)
	if _, err := hFG.Wait(context.Background()); err != nil {
		t.Fatalf("fg wait: %v", err)
	}

	// Idle resident processes must be trimmed to MaxIdleResidentProcesses (1), keeping main head warm
	// and reaping background idle processes while preserving persisted ACPSessionID!
	snapIdle := eng.ConcurrencySnapshot()
	if snapIdle.TotalActiveTurns != 0 || snapIdle.ActiveResidentProcesses != 0 {
		t.Fatalf("expected 0 active after all turns finish, got %+v", snapIdle)
	}
	if snapIdle.IdleResidentProcesses != 1 {
		t.Fatalf("expected IdleResidentProcesses == 1 (capped by MaxIdleResidentProcesses), got %d", snapIdle.IdleResidentProcesses)
	}
	if snapIdle.Metrics.IdleProcessesReaped < 2 {
		t.Fatalf("expected at least 2 idle processes reaped, got %d", snapIdle.Metrics.IdleProcessesReaped)
	}

	// Verify B1's persisted ACPSessionID is STILL intact and next turn on B1 D39-restores via session/resume!
	b1AfterReap, _, _ := eng.store.ResolveSegmentOrRef(b1.SegmentID)
	if b1AfterReap.ACPSessionID != b1Persisted.ACPSessionID {
		t.Fatalf("idle reap must preserve ACPSessionID: before=%q after=%q", b1Persisted.ACPSessionID, b1AfterReap.ACPSessionID)
	}
	restoresBefore := spec.restoreCalls.Load()
	if _, err := eng.ExecuteSegmentTurn(context.Background(), b1.SegmentID, "RES_B1_RESUME"); err != nil {
		t.Fatalf("resume B1 after idle reap: %v", err)
	}
	if spec.restoreCalls.Load() != restoresBefore+1 {
		t.Fatalf("expected D39 RestoreSession call after idle reap, before=%d after=%d", restoresBefore, spec.restoreCalls.Load())
	}

	// Advance clock past IdleReapMinutes (15m -> 20m) and reap all remaining idle slots.
	clk.Advance(20 * time.Minute)
	eng.ReapIdleSegmentSlots(clk.Now())
	snapReapedAll := eng.ConcurrencySnapshot()
	if snapReapedAll.IdleResidentProcesses != 0 {
		t.Fatalf("expected 0 idle resident processes after IdleReapMinutes timeout, got %d", snapReapedAll.IdleResidentProcesses)
	}
	assertZeroSlotLeaks(t, eng)
}

// TestP302_DeterministicCapacityReleaseAllFourPathsZeroLeaks verifies zero slot leaks across
// all four termination paths: success, error, cancellation (queued & in-flight), and process exit.
func TestP302_DeterministicCapacityReleaseAllFourPathsZeroLeaks(t *testing.T) {
	spec := newP302BlockingDriverSpec()
	eng := startP302TestEngine(t, spec, nil)

	// Tighten background cap to 1 so each release immediately proves the next queued turn unblocks.
	cfg := eng.ConcurrencyConfig()
	cfg.MaxBackgroundActiveTurns = 1
	eng.SetConcurrencyConfig(cfg)

	bSuccess := forkBackgroundTaskSegment(t, eng, "rel-ok", model.HarnessClaude, "claude-sonnet-4")
	bError := forkBackgroundTaskSegment(t, eng, "rel-err", model.HarnessClaude, "claude-sonnet-4")
	bCancelRun := forkBackgroundTaskSegment(t, eng, "rel-cancel-run", model.HarnessClaude, "claude-sonnet-4")
	bCancelQ := forkBackgroundTaskSegment(t, eng, "rel-cancel-q", model.HarnessClaude, "claude-sonnet-4")
	bProcExit := forkBackgroundTaskSegment(t, eng, "rel-exit", model.HarnessClaude, "claude-sonnet-4")
	bProcCrashNotify := forkBackgroundTaskSegment(t, eng, "rel-notify-exit", model.HarnessClaude, "claude-sonnet-4")
	bFinal := forkBackgroundTaskSegment(t, eng, "rel-final", model.HarnessClaude, "claude-sonnet-4")

	// 1. Success path.
	spec.setBehavior("REL_OK", p302TurnBehavior{replyText: "ok"})
	if _, err := eng.ExecuteSegmentTurn(context.Background(), bSuccess.SegmentID, "REL_OK"); err != nil {
		t.Fatalf("success turn failed: %v", err)
	}

	// 2. Error path (driver alive, returns prompt error).
	spec.setBehavior("REL_ERR", p302TurnBehavior{
		returnErr:       errors.New("transient model error"),
		killOnPromptErr: false,
	})
	if _, err := eng.ExecuteSegmentTurn(context.Background(), bError.SegmentID, "REL_ERR"); err == nil {
		t.Fatal("expected error turn to fail")
	}

	// 3. Cancellation path: (a) cancel queued item before launch + (b) cancel in-flight turn.
	cancelBlock := make(chan struct{})
	cancelEntered := spec.setBehavior("REL_CANCEL_RUN", p302TurnBehavior{blockCh: cancelBlock})
	spec.setBehavior("REL_CANCEL_Q", p302TurnBehavior{replyText: "must-not-run"})

	hCancelRun, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bCancelRun.SegmentID,
		Prompt:    "REL_CANCEL_RUN",
	})
	if err != nil {
		t.Fatalf("submit cancel-run: %v", err)
	}
	waitForSignal(t, cancelEntered, "cancel-run entered")

	hCancelQ, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bCancelQ.SegmentID,
		Prompt:    "REL_CANCEL_Q",
	})
	if err != nil {
		t.Fatalf("submit cancel-q: %v", err)
	}
	// Cancel queued item via CancelSegment (also cancels queued turns for that segment).
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}
	if _, cErr := eng.CancelSegment(owner, model.SegmentControlRequest{SegmentID: bCancelQ.SegmentID}); cErr != nil {
		t.Fatalf("CancelSegment(bCancelQ): %v", cErr)
	}
	if _, qErr := hCancelQ.Wait(context.Background()); !errors.Is(qErr, ErrTurnQueueCancelled) {
		t.Fatalf("expected ErrTurnQueueCancelled for cancelled queued segment, got %v", qErr)
	}

	// Now cancel the in-flight turn -> must release slot cleanly.
	hCancelRun.Cancel()
	if _, runErr := hCancelRun.Wait(context.Background()); !errors.Is(runErr, context.Canceled) {
		t.Fatalf("expected context.Canceled for cancelled in-flight turn, got %v", runErr)
	}
	if spec.promptCountForToken("REL_CANCEL_Q") != 0 {
		t.Fatal("cancelled queued segment launched spuriously")
	}

	// 4a. Process exit path via dead runner returning error (!Alive()).
	spec.setBehavior("REL_EXIT", p302TurnBehavior{
		returnErr:       errors.New("eof: subprocess died"),
		killOnPromptErr: true,
	})
	if _, err := eng.ExecuteSegmentTurn(context.Background(), bProcExit.SegmentID, "REL_EXIT"); err == nil {
		t.Fatal("expected process-exit turn to fail")
	}

	// 4b. Process exit path via explicit NotifySegmentProcessExit while a turn is hung and another is queued.
	hungBlock := make(chan struct{})
	hungEntered := spec.setBehavior("REL_HUNG", p302TurnBehavior{blockCh: hungBlock})
	finalEntered := spec.setBehavior("REL_FINAL", p302TurnBehavior{replyText: "final-ok"})

	hHung, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bProcCrashNotify.SegmentID,
		Prompt:    "REL_HUNG",
	})
	if err != nil {
		t.Fatalf("submit hung: %v", err)
	}
	waitForSignal(t, hungEntered, "hung turn entered")

	hFinal, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: bFinal.SegmentID,
		Prompt:    "REL_FINAL",
	})
	if err != nil {
		t.Fatalf("submit final: %v", err)
	}

	// Notify process exit -> immediately releases bProcCrashNotify's slot so bFinal runs!
	if released := eng.NotifySegmentProcessExit(bProcCrashNotify.SegmentID); released != 1 {
		t.Fatalf("expected NotifySegmentProcessExit to release 1 lease, got %d", released)
	}
	close(hungBlock)
	_, _ = hHung.Wait(context.Background())

	waitForSignal(t, finalEntered, "final turn unblocked after process exit")
	if finalMsg, err := hFinal.Wait(context.Background()); err != nil || !strings.Contains(finalMsg.Text, "final-ok") {
		t.Fatalf("final turn failed: msg=%+v err=%v", finalMsg, err)
	}

	// Verify sync.Once idempotency on manual lease release.
	lease, err := eng.Concurrency().AcquireTurnSlot(context.Background(), TurnAcquireRequest{
		SegmentID:   "manual-once-check",
		Harness:     model.HarnessClaude,
		SlotClass:   TurnSlotBackground,
		WakeupRole:  model.WakeupRoleNonHuman,
		EventSource: "task_fork",
		AllowQueue:  false,
	})
	if err != nil {
		t.Fatalf("AcquireTurnSlot manual check: %v", err)
	}
	lease.Release(ReleaseReasonSuccess)
	lease.Release(ReleaseReasonError)
	lease.Release(ReleaseReasonCancelled)
	if lease.ReleaseReason() != ReleaseReasonSuccess {
		t.Fatalf("sync.Once must preserve first ReleaseReason=%q, got %q", ReleaseReasonSuccess, lease.ReleaseReason())
	}

	snap := eng.ConcurrencySnapshot()
	if snap.Metrics.ReleasedBySuccess == 0 ||
		snap.Metrics.ReleasedByError == 0 ||
		snap.Metrics.ReleasedByCancelled == 0 ||
		snap.Metrics.ReleasedByProcessExit == 0 {
		t.Fatalf("expected all 4 release paths exercised (>0), got ok=%d err=%d cancel=%d exit=%d",
			snap.Metrics.ReleasedBySuccess,
			snap.Metrics.ReleasedByError,
			snap.Metrics.ReleasedByCancelled,
			snap.Metrics.ReleasedByProcessExit)
	}
	assertZeroSlotLeaks(t, eng)
}

// TestP302_ReviewRegressions_ReleaseReasonsReminderHOLRotateCancelAndSegmentBusy covers
// every review item raised on PR #76 (Gemini App + Margo):
//  1. CancelSegment on an in-flight turn records ReleasedByCancelled (NEVER ReleasedByProcessExit).
//  2. NeedsInference=true reminder under full bg=2/2 does NOT head-of-line block master CmdSendMessage
//     and does NOT hold a background slot while blocked on e.acpMu; once a bg slot opens, it runs.
//  3. Cold-slot checkpoint_rotate preserves the active turn lease on the rotated segment (respecting
//     HarnessMaxActiveTurns=1), SubmittedSegmentTurn.Cancel() reaches the rotated segment, and
//     calling Cancel() on a completed handle never cancels a newer turn on the same segment.
//  4. Two concurrent turns targeting the SAME background segment do NOT waste 2 global background
//     slots (2nd queues with WaitReasonSegmentBusy while an unrelated segment uses slot 2).
//  5. ForkSegmentLossless initializes slot.lastActiveAt so idle forked processes are reaped after
//     IdleReapMinutes while preserving persisted ACPSessionID.
func TestP302_ReviewRegressions_ReleaseReasonsReminderHOLRotateCancelAndSegmentBusy(t *testing.T) {
	t.Run("CancelSegmentInFlightCountsAsCancelledNotProcessExit", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

		seg := forkBackgroundTaskSegment(t, eng, "cancel-seg-inflight", model.HarnessClaude, "claude-sonnet-4")
		block := make(chan struct{})
		entered := spec.setBehavior("CANCEL_INFLIGHT_TOK", p302TurnBehavior{blockCh: block})

		h, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: seg.SegmentID,
			Prompt:    "CANCEL_INFLIGHT_TOK",
		})
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		waitForSignal(t, entered, "in-flight turn entered")

		if _, cErr := eng.CancelSegment(owner, model.SegmentControlRequest{SegmentID: seg.SegmentID}); cErr != nil {
			t.Fatalf("CancelSegment: %v", cErr)
		}
		_, _ = h.Wait(context.Background())

		snap := eng.ConcurrencySnapshot()
		if snap.Metrics.ReleasedByCancelled != 1 || snap.Metrics.ReleasedByProcessExit != 0 {
			t.Fatalf("CancelSegment must record ReleasedByCancelled=1 and ReleasedByProcessExit=0, got cancel=%d exit=%d",
				snap.Metrics.ReleasedByCancelled, snap.Metrics.ReleasedByProcessExit)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("NeedsInferenceReminderDoesNotHOLBlockMasterOrHoldSlotOnACPMu", func(t *testing.T) {
		clk := newControllableClock(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, clk)

		b1 := forkBackgroundTaskSegment(t, eng, "hol-b1", model.HarnessClaude, "claude-sonnet-4")
		b2 := forkBackgroundTaskSegment(t, eng, "hol-b2", model.HarnessClaude, "claude-sonnet-4")

		b1Unblock := make(chan struct{})
		b2Unblock := make(chan struct{})
		b1Entered := spec.setBehavior("HOL_B1", p302TurnBehavior{blockCh: b1Unblock})
		b2Entered := spec.setBehavior("HOL_B2", p302TurnBehavior{blockCh: b2Unblock})
		spec.setBehavior("HOL_MASTER_CHAT", p302TurnBehavior{replyText: "master-never-blocked-by-reminder"})
		remEntered := spec.setBehavior("REM_NEEDS_INF_HOL", p302TurnBehavior{replyText: "rem-followup-done"})

		h1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1.SegmentID, Prompt: "HOL_B1"})
		if err != nil {
			t.Fatalf("submit b1: %v", err)
		}
		h2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b2.SegmentID, Prompt: "HOL_B2"})
		if err != nil {
			t.Fatalf("submit b2: %v", err)
		}
		waitForSignal(t, b1Entered, "b1 entered")
		waitForSignal(t, b2Entered, "b2 entered")

		// Fire a NeedsInference=true reminder while bg=2/2 is saturated.
		fireAt := clk.Now().Add(10 * time.Second)
		if err := eng.Send(model.Command{
			Kind:           model.CmdAddReminder,
			Text:           "REM_NEEDS_INF_HOL",
			FireAt:         &fireAt,
			NeedsInference: true,
		}); err != nil {
			t.Fatalf("CmdAddReminder: %v", err)
		}
		clk.Advance(time.Minute)
		eng.checkDueReminders(context.Background(), clk.Now())

		// Now send a master message -> MUST NOT be head-of-line blocked by the queued reminder!
		events, unsub := eng.Subscribe()
		defer unsub()
		if err := eng.Send(model.Command{
			Kind: model.CmdSendMessage,
			Text: "HOL_MASTER_CHAT",
		}); err != nil {
			t.Fatalf("CmdSendMessage: %v", err)
		}

		gotMaster := false
		deadline := time.After(4 * time.Second)
		for !gotMaster {
			select {
			case ev := <-events:
				if ev.Kind == model.EventMessageAdded && ev.Message != nil &&
					ev.Message.Speaker == model.SpeakerDot &&
					strings.Contains(ev.Message.Text, "master-never-blocked-by-reminder") {
					gotMaster = true
				}
			case <-deadline:
				t.Fatalf("master message was head-of-line blocked by NeedsInference reminder while bg=2/2! snap=%+v", eng.ConcurrencySnapshot())
			}
		}
		if spec.promptCountForToken("REM_NEEDS_INF_HOL") != 0 {
			t.Fatal("NeedsInference reminder must not have stolen a slot while bg=2/2")
		}

		// Free one background slot -> deferred reminder wakes via onSlotFreed and completes!
		close(b1Unblock)
		if _, err := h1.Wait(context.Background()); err != nil {
			t.Fatalf("b1 wait: %v", err)
		}
		waitForSignal(t, remEntered, "deferred reminder woke after bg slot opened")

		close(b2Unblock)
		if _, err := h2.Wait(context.Background()); err != nil {
			t.Fatalf("b2 wait: %v", err)
		}
		waitUntil(t, 3*time.Second, "reminder turn drained", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})

		// Verify deliverTurn("reminder", ...) does NOT hold a background slot while blocked on e.acpMu.
		eng.acpMu.Lock()
		remErrCh := make(chan error, 1)
		go func() {
			remErrCh <- eng.deliverTurn(context.Background(), "reminder", "", "REM_WAIT_ACPMU", "", 0, 1)
		}()
		time.Sleep(50 * time.Millisecond)
		if bg := eng.ConcurrencySnapshot().BackgroundActive; bg != 0 {
			eng.acpMu.Unlock()
			t.Fatalf("reminder blocked on e.acpMu must hold 0 background slots, got %d", bg)
		}
		eng.acpMu.Unlock()
		if dErr := <-remErrCh; dErr != nil {
			t.Fatalf("reminder deliverTurn after acpMu unlock: %v", dErr)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("CheckpointRotatePreservesLeaseAndPostCompletionCancelSafety", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		spec.canResume = false
		spec.canLoad = false // force checkpoint_rotate on cold slot with persisted ACPSessionID
		eng := startP302TestEngine(t, spec, nil)
		eng.SetHarnessMaxActiveTurns(model.HarnessClaude, 1)

		segA := forkBackgroundTaskSegment(t, eng, "rot-seg-a", model.HarnessClaude, "claude-sonnet-4")
		segB := forkBackgroundTaskSegment(t, eng, "rot-seg-b", model.HarnessClaude, "claude-sonnet-4")

		// Seed persisted ACPSessionID on cold segA (no live slot in e.slots).
		if _, err := eng.store.SetSegmentACPSessionAtomic(segA.SegmentID, "old-cold-acp-sess"); err != nil {
			t.Fatalf("SetSegmentACPSessionAtomic: %v", err)
		}

		rotBlock := make(chan struct{})
		rotEntered := spec.setBehavior("ROT_BLOCK_TOK", p302TurnBehavior{blockCh: rotBlock})
		spec.setBehavior("ROT_OTHER_TOK", p302TurnBehavior{replyText: "other-after-rot"})

		hRot, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: segA.SegmentID,
			Prompt:    "ROT_BLOCK_TOK",
		})
		if err != nil {
			t.Fatalf("submit rotated turn: %v", err)
		}
		waitForSignal(t, rotEntered, "rotated turn entered prompt")

		// Verify lease was NOT released on old segment close and single-slot claude is STILL saturated!
		snapDuring := eng.ConcurrencySnapshot()
		if snapDuring.TotalActiveTurns != 1 || snapDuring.Metrics.ReleasedByProcessExit != 0 {
			t.Fatalf("checkpoint_rotate prematurely released active lease! snap=%+v", snapDuring)
		}
		rotatedSegID := snapDuring.ActiveTurns[0].SegmentID
		if rotatedSegID == segA.SegmentID || rotatedSegID == "" {
			t.Fatalf("expected active lease rebound to new rotated segment ID, got %q (old=%q)", rotatedSegID, segA.SegmentID)
		}

		// Second turn on claude MUST queue on WaitReasonHarnessConcurrencyCap blocking on rotatedSegID.
		var bQueued QueuedTurnInfo
		hB, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: segB.SegmentID,
			Prompt:    "ROT_OTHER_TOK",
			OnQueued:  func(info QueuedTurnInfo) { bQueued = info },
		})
		if err != nil {
			t.Fatalf("submit segB: %v", err)
		}
		if bQueued.WaitReason != WaitReasonHarnessConcurrencyCap || !slices.Contains(bQueued.BlockingSegmentIDs, rotatedSegID) {
			t.Fatalf("expected segB queued waiting on rotatedSegID %q, got %+v", rotatedSegID, bQueued)
		}

		// Cancel hRot -> cancels rotated segment cleanly, unblocks segB!
		hRot.Cancel()
		if _, rErr := hRot.Wait(context.Background()); !errors.Is(rErr, context.Canceled) {
			t.Fatalf("expected hRot cancelled after rotation, got %v", rErr)
		}
		if bMsg, err := hB.Wait(context.Background()); err != nil || !strings.Contains(bMsg.Text, "other-after-rot") {
			t.Fatalf("expected segB to complete after hRot cancel, got msg=%+v err=%v", bMsg, err)
		}

		// Post-completion hDone.Cancel() must NEVER cancel a newer turn hNext on the same segment!
		nextBlock := make(chan struct{})
		nextEntered := spec.setBehavior("POST_DONE_NEXT", p302TurnBehavior{blockCh: nextBlock, replyText: "next-survived"})
		hNext, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: segB.SegmentID,
			Prompt:    "POST_DONE_NEXT",
		})
		if err != nil {
			t.Fatalf("submit hNext: %v", err)
		}
		waitForSignal(t, nextEntered, "hNext entered on segB")

		// Calling Cancel on already-finished hB must be a pure no-op!
		hB.Cancel()
		time.Sleep(40 * time.Millisecond)
		close(nextBlock)
		if nextMsg, err := hNext.Wait(context.Background()); err != nil || !strings.Contains(nextMsg.Text, "next-survived") {
			t.Fatalf("calling Cancel on completed handle hB cancelled newer hNext! msg=%+v err=%v", nextMsg, err)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("SameSegmentConcurrentTurnsDoNotWasteGlobalBackgroundSlots", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil) // MaxBackgroundActiveTurns = 2

		segA := forkBackgroundTaskSegment(t, eng, "same-seg-a", model.HarnessClaude, "claude-sonnet-4")
		segB := forkBackgroundTaskSegment(t, eng, "same-seg-b", model.HarnessClaude, "claude-sonnet-4")

		a1Block := make(chan struct{})
		b1Block := make(chan struct{})
		a1Entered := spec.setBehavior("SAME_A1", p302TurnBehavior{blockCh: a1Block, replyText: "a1-done"})
		a2Entered := spec.setBehavior("SAME_A2", p302TurnBehavior{replyText: "a2-done"})
		b1Entered := spec.setBehavior("SAME_B1", p302TurnBehavior{blockCh: b1Block, replyText: "b1-done"})

		hA1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: segA.SegmentID, Prompt: "SAME_A1"})
		if err != nil {
			t.Fatalf("submit A1: %v", err)
		}
		waitForSignal(t, a1Entered, "A1 entered")

		// Second concurrent turn on SAME segA queues with WaitReasonSegmentBusy (0 global slots held).
		var a2Queued QueuedTurnInfo
		hA2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: segA.SegmentID,
			Prompt:    "SAME_A2",
			OnQueued:  func(info QueuedTurnInfo) { a2Queued = info },
		})
		if err != nil {
			t.Fatalf("submit A2: %v", err)
		}
		if a2Queued.WaitReason != WaitReasonSegmentBusy || !slices.Contains(a2Queued.BlockingSegmentIDs, segA.SegmentID) {
			t.Fatalf("expected A2 queued with WaitReasonSegmentBusy on %q, got %+v", segA.SegmentID, a2Queued)
		}

		// Unrelated segB MUST immediately acquire background slot 2/2!
		hB1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: segB.SegmentID, Prompt: "SAME_B1"})
		if err != nil {
			t.Fatalf("submit B1: %v", err)
		}
		waitForSignal(t, b1Entered, "B1 acquired 2nd background slot while A2 waited on segA")

		close(a1Block)
		if _, err := hA1.Wait(context.Background()); err != nil {
			t.Fatalf("A1 wait: %v", err)
		}
		waitForSignal(t, a2Entered, "A2 dispatched after A1 finished")
		if _, err := hA2.Wait(context.Background()); err != nil {
			t.Fatalf("A2 wait: %v", err)
		}
		close(b1Block)
		if _, err := hB1.Wait(context.Background()); err != nil {
			t.Fatalf("B1 wait: %v", err)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("ForkedIdleProcessInitializesLastActiveAtAndReapsOnIdleTimeout", func(t *testing.T) {
		clk := newControllableClock(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC))
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, clk)
		owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

		forkRes, fErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
			BranchRef:    "task/idle-fork-reap",
			Role:         model.SegmentRoleTask,
			WorkspaceDir: filepath.Join(t.TempDir(), "idle-fork-ws"),
			TaskID:       "task-idle-fork-reap",
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
		})
		if fErr != nil {
			t.Fatalf("ForkSegmentLossless: %v", fErr)
		}
		if snap := eng.ConcurrencySnapshot(); snap.IdleResidentProcesses != 1 {
			t.Fatalf("expected 1 idle resident process after ForkSegmentLossless, got %d", snap.IdleResidentProcesses)
		}

		// Advance clock past IdleReapMinutes (15m -> 20m) even though IdleResidentProcesses (1) <= MaxIdleResidentProcesses (4).
		clk.Advance(20 * time.Minute)
		reaped := eng.ReapIdleSegmentSlots(clk.Now())
		if reaped != 1 {
			t.Fatalf("expected forked idle process to be reaped after IdleReapMinutes, reaped=%d", reaped)
		}
		if snap := eng.ConcurrencySnapshot(); snap.IdleResidentProcesses != 0 {
			t.Fatalf("expected 0 idle resident processes after timeout reap, got %d", snap.IdleResidentProcesses)
		}
		persisted, _, _ := eng.store.ResolveSegmentOrRef(forkRes.Fork.Segment.SegmentID)
		if persisted.ACPSessionID == "" {
			t.Fatal("idle timeout reap must preserve persisted ACPSessionID")
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("ReminderDoesNotBusyLoopWhenMainSegmentActive", func(t *testing.T) {
		clk := newControllableClock(time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC))
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, clk)

		mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
		if err != nil {
			t.Fatalf("resolve main: %v", err)
		}

		// Hold main segment S1 active (while bg=0/2 is FREE!).
		s1Block := make(chan struct{})
		s1Entered := spec.setBehavior("BUSYLOOP_S1", p302TurnBehavior{blockCh: s1Block})
		remEntered := spec.setBehavior("BUSYLOOP_REM", p302TurnBehavior{replyText: "rem-after-s1"})

		hS1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: mainNode.SegmentID,
			Prompt:    "BUSYLOOP_S1",
		})
		if err != nil {
			t.Fatalf("submit S1: %v", err)
		}
		waitForSignal(t, s1Entered, "S1 active on main")

		// Verify CanAdmitBackgroundForSegment(main) is false while S1 is active,
		// so turnWorkerLoop skips QueueReminderFired without spinning on bbolt!
		if eng.Concurrency().CanAdmitBackgroundForSegment(mainNode.SegmentID, model.HarnessClaude) {
			t.Fatal("expected CanAdmitBackgroundForSegment(main) == false while main segment is active")
		}

		fireAt := clk.Now().Add(5 * time.Second)
		if err := eng.Send(model.Command{
			Kind:           model.CmdAddReminder,
			Text:           "BUSYLOOP_REM",
			FireAt:         &fireAt,
			NeedsInference: true,
		}); err != nil {
			t.Fatalf("CmdAddReminder: %v", err)
		}
		clk.Advance(time.Minute)
		eng.checkDueReminders(context.Background(), clk.Now())

		// Give turnWorkerLoop time; the reminder queue item must stay pending with Attempts == 0 (no busy-loop!).
		time.Sleep(120 * time.Millisecond)
		items, err := eng.store.ListQueueItems()
		if err != nil {
			t.Fatalf("ListQueueItems: %v", err)
		}
		foundRem := false
		for _, it := range items {
			if it.Kind == model.QueueReminderFired {
				foundRem = true
				if it.Attempts > 1 {
					t.Fatalf("turnWorkerLoop busy-looped on QueueReminderFired while main segment was active: attempts=%d", it.Attempts)
				}
			}
		}
		if !foundRem {
			t.Fatal("expected QueueReminderFired pending in store")
		}

		// Release S1 -> onSlotFreed wakes turnWorkerLoop and reminder runs cleanly!
		close(s1Block)
		if _, err := hS1.Wait(context.Background()); err != nil {
			t.Fatalf("S1 wait: %v", err)
		}
		waitForSignal(t, remEntered, "reminder ran once main segment freed")
		waitUntil(t, 3*time.Second, "all turns drained", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("DemoteForegroundDemotesPinnedWaitersAndRebindsFollowHeadMaster", func(t *testing.T) {
		cm := newConcurrencyManager(DefaultConcurrencyConfig(), time.Now)

		// Active foreground lease on S1.
		s1Lease, err := cm.AcquireTurnSlot(context.Background(), TurnAcquireRequest{
			SegmentID:   "seg-s1",
			BranchRef:   "main",
			Harness:     model.HarnessClaude,
			SlotClass:   TurnSlotForeground,
			WakeupRole:  model.WakeupRoleMaster,
			EventSource: "master",
		})
		if err != nil {
			t.Fatalf("acquire S1: %v", err)
		}

		// Queue 1: segment-pinned foreground waiter for S1 (must demote to background on S1 demotion).
		pinnedQueued := make(chan struct{})
		pinnedDone := make(chan *TurnLease, 1)
		go func() {
			l, lErr := cm.AcquireTurnSlot(context.Background(), TurnAcquireRequest{
				SegmentID:        "seg-s1",
				BranchRef:        "main",
				Harness:          model.HarnessClaude,
				SlotClass:        TurnSlotForeground,
				WakeupRole:       model.WakeupRoleMaster,
				EventSource:      "master",
				AllowQueue:       true,
				FollowBranchHead: false,
				OnQueued:         func(QueuedTurnInfo) { close(pinnedQueued) },
			})
			if lErr == nil {
				pinnedDone <- l
			}
		}()
		waitForSignal(t, pinnedQueued, "pinned S1 waiter queued")

		// Queue 2: FollowBranchHead master waiter (e.g. deliverTurn) initially seeing S1;
		// must rebind to S2 and acquire the freed foreground slot IMMEDIATELY on demotion!
		followQueued := make(chan struct{})
		followDone := make(chan *TurnLease, 1)
		go func() {
			l, lErr := cm.AcquireTurnSlot(context.Background(), TurnAcquireRequest{
				SegmentID:        "seg-s1",
				BranchRef:        "main",
				Harness:          model.HarnessClaude,
				SlotClass:        TurnSlotForeground,
				WakeupRole:       model.WakeupRoleMaster,
				EventSource:      "master",
				AllowQueue:       true,
				FollowBranchHead: true,
				OnQueued:         func(QueuedTurnInfo) { close(followQueued) },
			})
			if lErr == nil {
				followDone <- l
			}
		}()
		waitForSignal(t, followQueued, "follow-head master waiter queued")

		// Demote S1 -> S2: follow-head waiter immediately acquires foreground on seg-s2,
		// while pinned S1 waiter is demoted to TurnSlotBackground and cannot steal foreground!
		if !cm.DemoteForegroundToBackgroundWithNewHead("seg-s1", "seg-s2") {
			t.Fatal("expected DemoteForegroundToBackgroundWithNewHead to return true")
		}
		var s2Lease *TurnLease
		select {
		case s2Lease = <-followDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for FollowBranchHead master waiter to acquire freed foreground slot")
		}
		if s2Lease.Class() != TurnSlotForeground || s2Lease.SegmentID() != "seg-s2" {
			t.Fatalf("expected follow-head lease on foreground seg-s2, got class=%q seg=%q", s2Lease.Class(), s2Lease.SegmentID())
		}

		// Finish S1 -> pinned waiter runs as TurnSlotBackground (NOT foreground!).
		s1Lease.Release(ReleaseReasonSuccess)
		var pinnedLease *TurnLease
		select {
		case pinnedLease = <-pinnedDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for demoted pinned S1 waiter")
		}
		if pinnedLease.Class() != TurnSlotBackground {
			t.Fatalf("pinned S1 waiter must be demoted to TurnSlotBackground, got %q", pinnedLease.Class())
		}
		pinnedLease.Release(ReleaseReasonSuccess)
		s2Lease.Release(ReleaseReasonSuccess)
	})

	t.Run("SubmittedCancelWhileQueuedDeterministicallyReturnsErrTurnQueueCancelled", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		cfg := eng.ConcurrencyConfig()
		cfg.MaxBackgroundActiveTurns = 1
		eng.SetConcurrencyConfig(cfg)

		b1 := forkBackgroundTaskSegment(t, eng, "det-c-b1", model.HarnessClaude, "claude-sonnet-4")
		b2 := forkBackgroundTaskSegment(t, eng, "det-c-b2", model.HarnessClaude, "claude-sonnet-4")
		b1Block := make(chan struct{})
		b1Entered := spec.setBehavior("DET_C_B1", p302TurnBehavior{blockCh: b1Block})
		h1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1.SegmentID, Prompt: "DET_C_B1"})
		if err != nil {
			t.Fatalf("submit b1: %v", err)
		}
		waitForSignal(t, b1Entered, "b1 entered")

		// Repeat 20 times to confirm zero select-race returning context.Canceled instead of ErrTurnQueueCancelled!
		for i := 0; i < 20; i++ {
			hq, qErr := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
				SegmentID: b2.SegmentID,
				Prompt:    fmt.Sprintf("DET_C_Q_%d", i),
			})
			if qErr != nil {
				t.Fatalf("submit queued %d: %v", i, qErr)
			}
			hq.Cancel()
			if _, wErr := hq.Wait(context.Background()); !errors.Is(wErr, ErrTurnQueueCancelled) {
				t.Fatalf("iter %d: expected ErrTurnQueueCancelled, got %v", i, wErr)
			}
		}

		close(b1Block)
		if _, err := h1.Wait(context.Background()); err != nil {
			t.Fatalf("b1 wait: %v", err)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("PreemptedS2AdoptedByDeliverTurnWithoutStrandingIntoS3", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

		// Seed S1 with TurnCount > 0 in legacy SegmentState so NeedsRotation/TurnCount would
		// have caused S2 -> S3 double-rotation if legacy SegmentState wasn't reset on preempt.
		events, unsub := eng.Subscribe()
		defer unsub()
		spec.setBehavior("SEED_S1_LEGACY", p302TurnBehavior{replyText: "seed-s1-done"})
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "SEED_S1_LEGACY"}); err != nil {
			t.Fatalf("seed CmdSendMessage: %v", err)
		}
		gotSeed := false
		deadline := time.After(4 * time.Second)
		for !gotSeed {
			select {
			case ev := <-events:
				if ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "seed-s1-done") {
					gotSeed = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for seed S1 turn")
			}
		}
		waitUntil(t, 3*time.Second, "seed S1 lease released", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})
		// Clear seed token so S2's wakeup prompt (which includes recent history) matches DELIVER_ON_S2 deterministically.
		spec.clearBehavior("SEED_S1_LEGACY")

		s1Node, _, err := eng.store.ResolveSegmentOrRef("main")
		if err != nil {
			t.Fatalf("resolve main S1: %v", err)
		}
		s1Block := make(chan struct{})
		s1Entered := spec.setBehavior("CONSTRUCT_S1_FOR_S2", p302TurnBehavior{
			blockCh:       s1Block,
			emitToolStart: true,
			replyText:     "s1-bg-done",
		})
		hS1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: s1Node.SegmentID,
			Prompt:    "CONSTRUCT_S1_FOR_S2",
		})
		if err != nil {
			t.Fatalf("submit S1 construct: %v", err)
		}
		waitForSignal(t, s1Entered, "S1 constructing")
		waitUntil(t, 3*time.Second, "S1 TurnPhaseConstructing", func() bool {
			return eng.getSegmentTurnPhase(s1Node.SegmentID) == model.TurnPhaseConstructing
		})

		// Preempt S1 -> S2.
		preResp, pErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
			BranchRef: "main",
			Text:      "preempt S1 into S2",
		})
		if pErr != nil || !preResp.Preempted || preResp.NewForegroundSegmentID == "" {
			t.Fatalf("expected preemption S1->S2, got resp=%+v err=%v", preResp, pErr)
		}
		s2ID := preResp.NewForegroundSegmentID

		// Run deliverTurn via CmdSendMessage while S1 is still running in background -> MUST adopt S2 (NOT rotate to S3)!
		spec.setBehavior("DELIVER_ON_S2", p302TurnBehavior{replyText: "adopted-s2-ok"})
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "DELIVER_ON_S2"}); err != nil {
			t.Fatalf("CmdSendMessage on S2: %v", err)
		}
		gotS2 := false
		s2Deadline := time.After(4 * time.Second)
		for !gotS2 {
			select {
			case ev := <-events:
				if ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "adopted-s2-ok") {
					gotS2 = true
				}
			case <-s2Deadline:
				t.Fatal("timed out waiting for deliverTurn reply on S2")
			}
		}

		// Verify HEAD(main) is STILL s2ID and s2ID was NOT sealed/rotated into S3!
		curHead, _, err := eng.store.ResolveSegmentOrRef("main")
		if err != nil {
			t.Fatalf("resolve main after deliverTurn: %v", err)
		}
		if curHead.SegmentID != s2ID || curHead.IsTerminal() {
			t.Fatalf("deliverTurn stranded S2 into %q (terminal=%v), expected active HEAD(main) == %q",
				curHead.SegmentID, curHead.IsTerminal(), s2ID)
		}
		segState, _ := eng.store.GetSegmentState()
		if segState.SegmentID != s2ID {
			t.Fatalf("expected legacy SegmentState.SegmentID == %q, got %q", s2ID, segState.SegmentID)
		}

		close(s1Block)
		if _, err := hS1.Wait(context.Background()); err != nil {
			t.Fatalf("S1 bg finish: %v", err)
		}
		waitUntil(t, 3*time.Second, "deliverTurn on S2 finished releasing lease", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("DuplicateQueueIDsCancelOnlyTargetEntryAndDemoteQueuedOnlyReturnsTrue", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		cfg := eng.ConcurrencyConfig()
		cfg.MaxBackgroundActiveTurns = 1
		eng.SetConcurrencyConfig(cfg)

		b1 := forkBackgroundTaskSegment(t, eng, "dupq-b1", model.HarnessClaude, "claude-sonnet-4")
		b2 := forkBackgroundTaskSegment(t, eng, "dupq-b2", model.HarnessClaude, "claude-sonnet-4")
		b3 := forkBackgroundTaskSegment(t, eng, "dupq-b3", model.HarnessClaude, "claude-sonnet-4")

		b1Block := make(chan struct{})
		b1Entered := spec.setBehavior("DUPQ_B1", p302TurnBehavior{blockCh: b1Block})
		spec.setBehavior("DUPQ_B2", p302TurnBehavior{replyText: "b2-must-cancel"})
		spec.setBehavior("DUPQ_B3", p302TurnBehavior{replyText: "b3-must-run"})

		h1, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{SegmentID: b1.SegmentID, Prompt: "DUPQ_B1"})
		if err != nil {
			t.Fatalf("submit b1: %v", err)
		}
		waitForSignal(t, b1Entered, "b1 entered")

		// Two queued turns deliberately passing the SAME caller QueueID!
		h2, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			QueueID:   "shared-dup-qid",
			SegmentID: b2.SegmentID,
			Prompt:    "DUPQ_B2",
		})
		if err != nil {
			t.Fatalf("submit b2: %v", err)
		}
		h3, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			QueueID:   "shared-dup-qid",
			SegmentID: b3.SegmentID,
			Prompt:    "DUPQ_B3",
		})
		if err != nil {
			t.Fatalf("submit b3: %v", err)
		}

		// Cancelling h2 must cancel ONLY h2 (by exact entry pointer), leaving h3 intact!
		h2.Cancel()
		if _, wErr := h2.Wait(context.Background()); !errors.Is(wErr, ErrTurnQueueCancelled) {
			t.Fatalf("expected h2 ErrTurnQueueCancelled, got %v", wErr)
		}

		close(b1Block)
		if _, err := h1.Wait(context.Background()); err != nil {
			t.Fatalf("b1 wait: %v", err)
		}
		if m3, err := h3.Wait(context.Background()); err != nil || !strings.Contains(m3.Text, "b3-must-run") {
			t.Fatalf("expected h3 to survive h2's duplicate QueueID cancel, got msg=%+v err=%v", m3, err)
		}
		assertZeroSlotLeaks(t, eng)

		// Also verify DemoteForegroundToBackgroundWithNewHead returns true & increments
		// ForegroundDemotions when only a queued foreground entry existed.
		cm := newConcurrencyManager(ConcurrencyConfig{
			ReservedForegroundSlots:  1,
			MaxBackgroundActiveTurns: 2,
			HarnessMaxActiveTurns:    map[string]int{"claude": 1},
		}, time.Now)
		bgHold, err := cm.AcquireTurnSlot(context.Background(), TurnAcquireRequest{
			SegmentID:   "bg-blocker",
			Harness:     model.HarnessClaude,
			SlotClass:   TurnSlotBackground,
			WakeupRole:  model.WakeupRoleNonHuman,
			EventSource: "task_fork",
		})
		if err != nil {
			t.Fatalf("bgHold: %v", err)
		}
		queuedCh := make(chan struct{})
		doneCh := make(chan *TurnLease, 1)
		go func() {
			l, lErr := cm.AcquireTurnSlot(context.Background(), TurnAcquireRequest{
				SegmentID:   "seg-s1",
				BranchRef:   "main",
				Harness:     model.HarnessClaude,
				SlotClass:   TurnSlotForeground,
				WakeupRole:  model.WakeupRoleMaster,
				EventSource: "master",
				AllowQueue:  true,
				OnQueued:    func(QueuedTurnInfo) { close(queuedCh) },
			})
			if lErr == nil {
				doneCh <- l
			}
		}()
		waitForSignal(t, queuedCh, "queued foreground waiter on single-slot harness")
		if !cm.DemoteForegroundToBackgroundWithNewHead("seg-s1", "seg-s2") {
			t.Fatal("expected DemoteForegroundToBackgroundWithNewHead to return true when queued foreground entry was demoted")
		}
		if cm.Snapshot(0, 0, nil).Metrics.ForegroundDemotions != 1 {
			t.Fatal("expected ForegroundDemotions == 1 after queued-only demotion")
		}
		bgHold.Release(ReleaseReasonSuccess)
		l := <-doneCh
		if l.Class() != TurnSlotBackground {
			t.Fatalf("expected queued S1 waiter demoted to TurnSlotBackground, got %q", l.Class())
		}
		l.Release(ReleaseReasonSuccess)
	})

	t.Run("DeliverTurnConstructingPreemptedBySendSegmentMessage", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-ui"}

		s1Node, _, err := eng.store.ResolveSegmentOrRef("main")
		if err != nil {
			t.Fatalf("resolve main: %v", err)
		}
		s1Block := make(chan struct{})
		s1Entered := spec.setBehavior("DELIV_PREEMPT_S1", p302TurnBehavior{
			blockCh:       s1Block,
			emitToolStart: true,
			replyText:     "deliv-s1-done",
		})
		spec.setBehavior("DELIV_PREEMPT_S2", p302TurnBehavior{replyText: "deliv-s2-instant"})

		// Start foreground turn via CmdSendMessage -> deliverTurn (updates e.turnPhase, not slot.turnPhase).
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "DELIV_PREEMPT_S1"}); err != nil {
			t.Fatalf("CmdSendMessage S1: %v", err)
		}
		waitForSignal(t, s1Entered, "deliverTurn S1 entered prompt")
		waitUntil(t, 3*time.Second, "engine TurnPhaseConstructing", func() bool {
			return eng.TurnPhase() == model.TurnPhaseConstructing
		})

		// SendSegmentMessage calls getOrCreateSlot(S1) before getSegmentTurnPhase(S1);
		// getSegmentTurnPhase MUST fall back to e.turnPhase and trigger D163 preemption S1 -> S2!
		preResp, pErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
			BranchRef: "main",
			Text:      "master interrupt during deliverTurn construction",
		})
		if pErr != nil {
			t.Fatalf("SendSegmentMessage interrupt: %v", pErr)
		}
		if !preResp.Preempted || preResp.DemotedSegmentID != s1Node.SegmentID || preResp.NewForegroundSegmentID == "" {
			t.Fatalf("expected D163 passive preemption of deliverTurn S1->S2, got %+v", preResp)
		}
		s2ID := preResp.NewForegroundSegmentID

		// Verify S1's deliverTurn lease was demoted to background and foreground slot is free for S2!
		snapPre := eng.ConcurrencySnapshot()
		if snapPre.ForegroundActive != 0 || snapPre.BackgroundActive != 1 {
			t.Fatalf("expected S1 demoted to bg (fg=0, bg=1), got fg=%d bg=%d active=%+v",
				snapPre.ForegroundActive, snapPre.BackgroundActive, snapPre.ActiveTurns)
		}
		if !snapPre.ActiveTurns[0].DemotedFromFG {
			t.Fatalf("expected S1 active turn marked DemotedFromFG=true, got %+v", snapPre.ActiveTurns[0])
		}

		// Execute S2 immediately on reserved foreground slot while S1's deliverTurn stays blocked!
		s2Msg, s2Err := eng.ExecuteSegmentTurn(context.Background(), s2ID, "DELIV_PREEMPT_S2")
		if s2Err != nil || !strings.Contains(s2Msg.Text, "deliv-s2-instant") {
			t.Fatalf("S2 immediate foreground turn failed: msg=%+v err=%v", s2Msg, s2Err)
		}

		close(s1Block)
		waitUntil(t, 3*time.Second, "demoted S1 deliverTurn finished", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})
		// Fencing check: demoted S1 finishing must NOT write S1's turn onto S2's SegmentState!
		stAfterS1, stErr := eng.store.GetSegmentState()
		if stErr != nil {
			t.Fatalf("GetSegmentState after S1: %v", stErr)
		}
		if stAfterS1.SegmentID != s2ID || stAfterS1.TurnCount != 0 {
			t.Fatalf("demoted S1 mutated S2 SegmentState! expected seg=%q turnCount=0, got seg=%q turnCount=%d",
				s2ID, stAfterS1.SegmentID, stAfterS1.TurnCount)
		}
		s1After, okS1, nErr := eng.store.GetSegmentNode(s1Node.SegmentID)
		if nErr != nil || !okS1 || s1After.Checkpoint == nil || s1After.Checkpoint.SegmentID != s1Node.SegmentID || s1After.TurnCount < 1 {
			t.Fatalf("expected demoted S1 completion persisted onto S1 itself, got node=%+v err=%v", s1After, nErr)
		}
		snapEnd := eng.ConcurrencySnapshot()
		if snapEnd.Metrics.ReleasedByProcessExit != 0 || snapEnd.Metrics.ReleasedByError != 0 {
			t.Fatalf("expected 0 error/process_exit releases, got err=%d exit=%d",
				snapEnd.Metrics.ReleasedByError, snapEnd.Metrics.ReleasedByProcessExit)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("CmdSendMessagePreemptsDeliverTurnAndFencesDemotedCompletionToS1", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)
		evCh, unsub := eng.Subscribe()
		defer unsub()

		s1Node, _, err := eng.store.ResolveSegmentOrRef("main")
		if err != nil {
			t.Fatalf("resolve main: %v", err)
		}
		s1ID := s1Node.SegmentID

		s1Block := make(chan struct{})
		s1Entered := spec.setBehavior("CMD_PREEMPT_S1_TOK", p302TurnBehavior{
			blockCh:       s1Block,
			emitToolStart: true,
			replyText:     "cmd-s1-bg-done",
		})
		spec.setBehavior("CMD_PREEMPT_S2_TOK", p302TurnBehavior{
			replyText: "cmd-s2-instant",
		})

		// 1. Old turn enters via CmdSendMessage (legacy UI entry point) and enters TurnPhaseConstructing on S1.
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "CMD_PREEMPT_S1_TOK"}); err != nil {
			t.Fatalf("CmdSendMessage S1: %v", err)
		}
		waitForSignal(t, s1Entered, "CmdSendMessage S1 entered deliverTurn prompt")
		// Clear S1 token behavior once S1 is in-flight so S2's wakeup prompt (which includes recent history)
		// deterministically matches CMD_PREEMPT_S2_TOK rather than map-order matching CMD_PREEMPT_S1_TOK.
		spec.clearBehavior("CMD_PREEMPT_S1_TOK")
		waitUntil(t, 3*time.Second, "S1 reached TurnPhaseConstructing", func() bool {
			return eng.TurnPhase() == model.TurnPhaseConstructing
		})
		s1StateBefore, err := eng.store.GetSegmentState()
		if err != nil {
			t.Fatalf("GetSegmentState S1: %v", err)
		}
		if s1StateBefore.SegmentID != s1ID || s1StateBefore.ACPSessionID == "" {
			t.Fatalf("expected active S1 state before preemption, got %+v", s1StateBefore)
		}

		// 2. Interrupting new turn ALSO enters via CmdSendMessage while S1 is still blocked in Prompt!
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "CMD_PREEMPT_S2_TOK"}); err != nil {
			t.Fatalf("CmdSendMessage S2 interrupt: %v", err)
		}

		// HEAD(main) must immediately advance S1 -> S2 without waiting for S1 to finish.
		mainBr, okBr, brErr := eng.store.GetBranch("main")
		if brErr != nil || !okBr || mainBr.HeadSegmentID == "" || mainBr.HeadSegmentID == s1ID {
			t.Fatalf("expected HEAD(main) advanced from %q to new S2, got %+v err=%v", s1ID, mainBr, brErr)
		}
		s2ID := mainBr.HeadSegmentID

		// 3. S2's CmdSendMessage MUST complete immediately on the reserved foreground slot WHILE S1 stays blocked!
		var s2DotMsg model.HistoryMessage
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for s2DotMsg.ID == "" {
			select {
			case ev := <-evCh:
				if ev.Kind == model.EventMessageAdded && ev.Message != nil &&
					ev.Message.Speaker == model.SpeakerDot && strings.Contains(ev.Message.Text, "cmd-s2-instant") {
					s2DotMsg = *ev.Message
				}
			case <-deadline.C:
				t.Fatalf("timed out waiting for S2 CmdSendMessage to complete while S1 is blocked; snap=%+v", eng.ConcurrencySnapshot())
			}
		}
		if s2DotMsg.SegmentID != s2ID {
			t.Fatalf("expected S2 dot reply tagged with %q, got %q", s2ID, s2DotMsg.SegmentID)
		}

		// Wait until S2's foreground lease is released while S1 is STILL running in background (fg=0, bg=1).
		waitUntil(t, 3*time.Second, "S2 foreground turn finished while S1 still blocked in bg", func() bool {
			s := eng.ConcurrencySnapshot()
			return s.ForegroundActive == 0 && s.BackgroundActive == 1
		})
		snapMid := eng.ConcurrencySnapshot()
		if len(snapMid.ActiveTurns) != 1 || snapMid.ActiveTurns[0].SegmentID != s1ID || !snapMid.ActiveTurns[0].DemotedFromFG {
			t.Fatalf("expected only demoted S1 active in background while S2 already finished, got %+v", snapMid.ActiveTurns)
		}

		// Capture S2's committed SegmentState & SegmentCheckpoint before S1 completes.
		s2StateBeforeS1Done, err := eng.store.GetSegmentState()
		if err != nil {
			t.Fatalf("GetSegmentState S2: %v", err)
		}
		if s2StateBeforeS1Done.SegmentID != s2ID || s2StateBeforeS1Done.TurnCount != 1 || s2StateBeforeS1Done.LastConfirmedMsgID != s2DotMsg.ID {
			t.Fatalf("unexpected S2 SegmentState before S1 finishes: %+v", s2StateBeforeS1Done)
		}
		if s2StateBeforeS1Done.ACPSessionID == "" || s2StateBeforeS1Done.ACPSessionID == s1StateBefore.ACPSessionID {
			t.Fatalf("expected S2 to have its own fresh ACPSessionID distinct from S1 (%q), got %q",
				s1StateBefore.ACPSessionID, s2StateBeforeS1Done.ACPSessionID)
		}
		s2NodeBeforeS1Done, okS2, err := eng.store.GetSegmentNode(s2ID)
		if err != nil || !okS2 || s2NodeBeforeS1Done.Checkpoint == nil || s2NodeBeforeS1Done.Checkpoint.LastConfirmedMsgID != s2DotMsg.ID {
			t.Fatalf("expected S2 checkpoint recorded for %q before S1 finishes, got node=%+v err=%v", s2DotMsg.ID, s2NodeBeforeS1Done, err)
		}

		// 4. Unblock S1 so the demoted background deliverTurn completes.
		close(s1Block)

		var s1DotMsg model.HistoryMessage
		s1Deadline := time.NewTimer(5 * time.Second)
		defer s1Deadline.Stop()
		for s1DotMsg.ID == "" {
			select {
			case ev := <-evCh:
				if ev.Kind == model.EventMessageAdded && ev.Message != nil &&
					ev.Message.Speaker == model.SpeakerDot && strings.Contains(ev.Message.Text, "cmd-s1-bg-done") {
					s1DotMsg = *ev.Message
				}
			case <-s1Deadline.C:
				t.Fatalf("timed out waiting for demoted S1 dot reply; snap=%+v", eng.ConcurrencySnapshot())
			}
		}
		if s1DotMsg.SegmentID != s1ID {
			t.Fatalf("expected demoted S1 reply tagged with %q, got %q", s1ID, s1DotMsg.SegmentID)
		}
		waitUntil(t, 3*time.Second, "all active turns drained after S1 completion", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})

		// 5. Verify strict fencing: S2's SegmentState & S2's checkpoint MUST be completely untouched by S1!
		s2StateAfterS1Done, err := eng.store.GetSegmentState()
		if err != nil {
			t.Fatalf("GetSegmentState S2 after S1: %v", err)
		}
		if s2StateAfterS1Done.SegmentID != s2ID ||
			s2StateAfterS1Done.TurnCount != s2StateBeforeS1Done.TurnCount ||
			s2StateAfterS1Done.EstimatedTokens != s2StateBeforeS1Done.EstimatedTokens ||
			s2StateAfterS1Done.LastConfirmedMsgID != s2DotMsg.ID ||
			s2StateAfterS1Done.LastHistoryMsgID != s2DotMsg.ID {
			t.Fatalf("demoted S1 clobbered S2 SegmentState! before=%+v after=%+v", s2StateBeforeS1Done, s2StateAfterS1Done)
		}
		s2NodeAfterS1Done, okS2After, err := eng.store.GetSegmentNode(s2ID)
		if err != nil || !okS2After || s2NodeAfterS1Done.Checkpoint == nil ||
			s2NodeAfterS1Done.Checkpoint.LastConfirmedMsgID != s2DotMsg.ID ||
			s2NodeAfterS1Done.Checkpoint.EstimatedTokens != s2NodeBeforeS1Done.Checkpoint.EstimatedTokens {
			t.Fatalf("demoted S1 clobbered S2 checkpoint! before=%+v after=%+v err=%v",
				s2NodeBeforeS1Done.Checkpoint, s2NodeAfterS1Done.Checkpoint, err)
		}

		// 6. Verify demoted S1 persisted its own completion metadata & checkpoint onto S1 itself!
		s1NodeAfter, okS1After, err := eng.store.GetSegmentNode(s1ID)
		if err != nil || !okS1After {
			t.Fatalf("GetSegmentNode S1 after completion: ok=%v err=%v", okS1After, err)
		}
		if !s1NodeAfter.Background || s1NodeAfter.TurnCount < 1 || s1NodeAfter.EstimatedTokens <= 0 {
			t.Fatalf("expected demoted S1 node to persist background completion counters, got %+v", s1NodeAfter)
		}
		if s1NodeAfter.Checkpoint == nil ||
			s1NodeAfter.Checkpoint.SegmentID != s1ID ||
			s1NodeAfter.Checkpoint.LastConfirmedMsgID != s1DotMsg.ID ||
			s1NodeAfter.Checkpoint.EstimatedTokens <= 0 {
			t.Fatalf("expected demoted S1 checkpoint updated with %q, got %+v", s1DotMsg.ID, s1NodeAfter.Checkpoint)
		}

		snapEnd := eng.ConcurrencySnapshot()
		if snapEnd.Metrics.ReleasedByError != 0 || snapEnd.Metrics.ReleasedByProcessExit != 0 {
			t.Fatalf("expected 0 error/process_exit releases, got err=%d exit=%d",
				snapEnd.Metrics.ReleasedByError, snapEnd.Metrics.ReleasedByProcessExit)
		}
		assertZeroSlotLeaks(t, eng)
	})

	t.Run("DeliverTurnWithdrawnMidFlightCountsAsCancelledNotError", func(t *testing.T) {
		spec := newP302BlockingDriverSpec()
		eng := startP302TestEngine(t, spec, nil)

		wdBlock := make(chan struct{})
		wdEntered := spec.setBehavior("WITHDRAW_DELIV_TOK", p302TurnBehavior{blockCh: wdBlock, replyText: "never-commit"})
		if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "WITHDRAW_DELIV_TOK"}); err != nil {
			t.Fatalf("CmdSendMessage: %v", err)
		}
		waitForSignal(t, wdEntered, "deliverTurn entered")

		// Locate the persisted master message ID and withdraw it while in-flight.
		msgs, err := eng.history.Recent(10)
		if err != nil || len(msgs) == 0 {
			t.Fatalf("history.Recent: msgs=%v err=%v", msgs, err)
		}
		var msgID string
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Speaker == model.SpeakerMaster && strings.Contains(msgs[i].Text, "WITHDRAW_DELIV_TOK") {
				msgID = msgs[i].ID
				break
			}
		}
		if msgID == "" {
			t.Fatal("failed to locate master message ID")
		}
		// Mark cancelled in queue (without cancelling context first) and unblock prompt so
		// deliverTurn hits the post-prompt `isQueueItemCancelled(queueSeq)` branch (line 799)!
		if _, cErr := eng.store.CancelQueueItemByRef(msgID, "withdrawn_by_master"); cErr != nil {
			t.Fatalf("CancelQueueItemByRef: %v", cErr)
		}
		close(wdBlock)
		waitUntil(t, 3*time.Second, "withdrawn deliverTurn released lease", func() bool {
			return eng.ConcurrencySnapshot().TotalActiveTurns == 0
		})

		snap := eng.ConcurrencySnapshot()
		if snap.Metrics.ReleasedByCancelled != 1 || snap.Metrics.ReleasedByError != 0 || snap.Metrics.ReleasedByProcessExit != 0 {
			t.Fatalf("withdrawn deliverTurn must record ReleasedByCancelled=1, err=0, exit=0; got cancel=%d err=%d exit=%d",
				snap.Metrics.ReleasedByCancelled, snap.Metrics.ReleasedByError, snap.Metrics.ReleasedByProcessExit)
		}
		assertZeroSlotLeaks(t, eng)
	})
}
