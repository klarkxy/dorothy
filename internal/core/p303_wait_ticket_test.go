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

// --- Controllable Mock ACP Driver for P3-03 / V3-03 (D146, D158) ---

type p303PromptAction struct {
	blockCh    <-chan struct{}
	replyText  string
	returnErr  error
	onPromptFn func(ctx context.Context, sessionID, text string) error
}

type p303DriverSpec struct {
	mu           sync.Mutex
	sessSeq      atomic.Int32
	runnerCount  atomic.Int32
	aliveRunners atomic.Int32
	totalPrompts atomic.Int32
	restoreCalls atomic.Int32
	canResume    bool
	canLoad      bool
	failRestore  bool
	actions      map[string]p303PromptAction
	enteredByKey map[string]chan struct{}
	promptsByKey map[string]int
	promptTexts  []string
}

func newP303DriverSpec(canResume, canLoad bool) *p303DriverSpec {
	return &p303DriverSpec{
		canResume:    canResume,
		canLoad:      canLoad,
		actions:      make(map[string]p303PromptAction),
		enteredByKey: make(map[string]chan struct{}),
		promptsByKey: make(map[string]int),
	}
}

func (s *p303DriverSpec) setAction(token string, act p303PromptAction) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actions[token] = act
	ch := make(chan struct{})
	s.enteredByKey[token] = ch
	return ch
}

func (s *p303DriverSpec) countFor(token string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.promptsByKey[token]
}

func (s *p303DriverSpec) countContaining(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, txt := range s.promptTexts {
		if strings.Contains(txt, sub) {
			n++
		}
	}
	return n
}

func (s *p303DriverSpec) newRunner() acpclient.SessionRunner {
	return &p303MockRunner{spec: s}
}

type p303MockRunner struct {
	spec  *p303DriverSpec
	mu    sync.RWMutex
	alive atomic.Bool
	opts  acpclient.StartOptions
	meta  acpclient.ProbeResult
}

var (
	_ acpclient.SessionRunner           = (*p303MockRunner)(nil)
	_ acpclient.SessionMetadataProvider = (*p303MockRunner)(nil)
)

func (r *p303MockRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	r.mu.Lock()
	r.opts = opts
	r.meta = acpclient.ProbeResult{
		CurrentModel:        firstNonEmptyString(opts.Config.Model, "mock-p303-model"),
		CurrentEffort:       firstNonEmptyString(opts.Config.Effort, "low"),
		LoginEnvFingerprint: "mock-p303-fp-" + string(opts.Config.Kind),
	}
	r.mu.Unlock()
	if r.alive.CompareAndSwap(false, true) {
		r.spec.runnerCount.Add(1)
		r.spec.aliveRunners.Add(1)
	}
	return nil
}

func (r *p303MockRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	r.mu.Lock()
	if strings.TrimSpace(modelID) != "" {
		r.meta.CurrentModel = strings.TrimSpace(modelID)
	}
	kind := r.opts.Config.Kind
	r.mu.Unlock()
	return fmt.Sprintf("acp-p303-%s-%04d", kind, r.spec.sessSeq.Add(1)), nil
}

func (r *p303MockRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	r.spec.restoreCalls.Add(1)
	if r.spec.failRestore {
		return "", errors.New("mock restore failed")
	}
	if r.spec.canResume {
		return acpclient.RestoreMethodResume, nil
	}
	if r.spec.canLoad {
		return acpclient.RestoreMethodLoad, nil
	}
	return "", errors.New("restore unsupported")
}

func (r *p303MockRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	r.spec.totalPrompts.Add(1)

	var matched string
	var act p303PromptAction
	var entered chan struct{}

	r.spec.mu.Lock()
	r.spec.promptTexts = append(r.spec.promptTexts, text)
	for tok, a := range r.spec.actions {
		if strings.Contains(text, tok) {
			matched = tok
			act = a
			r.spec.promptsByKey[tok]++
			entered = r.spec.enteredByKey[tok]
			break
		}
	}
	r.spec.mu.Unlock()

	if entered != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
	}

	if act.onPromptFn != nil {
		if err := act.onPromptFn(ctx, sessionID, text); err != nil {
			return "", err
		}
	}

	if act.blockCh != nil {
		select {
		case <-act.blockCh:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if act.returnErr != nil {
		return "", act.returnErr
	}

	reply := act.replyText
	if reply == "" {
		if matched != "" {
			reply = fmt.Sprintf("p303-ok:%s:%s", matched, sessionID)
		} else {
			reply = fmt.Sprintf("p303-ok:%s", sessionID)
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

func (r *p303MockRunner) Cancel(ctx context.Context, sessionID string) error {
	return nil
}

func (r *p303MockRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{
		ProtocolVersion: 1,
		AgentName:       "p303-mock",
		CanResume:       r.spec.canResume,
		CanLoad:         r.spec.canLoad,
	}
}

func (r *p303MockRunner) Alive() bool {
	return r.alive.Load()
}

func (r *p303MockRunner) Close() error {
	if r.alive.CompareAndSwap(true, false) {
		r.spec.aliveRunners.Add(-1)
	}
	return nil
}

func (r *p303MockRunner) SessionMetadata() acpclient.ProbeResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.meta
}

// --- Shared P3-03 Test Harness ---

type p303FakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newP303Clock(t time.Time) *p303FakeClock {
	return &p303FakeClock{cur: t.UTC()}
}

func (c *p303FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *p303FakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
	return c.cur
}

func newP303Config(dataDir, workDir string) model.AppConfig {
	cfg := model.DefaultConfig(dataDir)
	cfg.WorkspaceDir = workDir
	cfg.Harness = model.HarnessConfig{
		Kind:   model.HarnessClaude,
		Model:  "claude-sonnet-4",
		Effort: "low",
	}
	cfg.IdleReapMinutes = 10
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		string(model.HarnessClaude): {
			HarnessID:              string(model.HarnessClaude),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: true,
			LoginEnvFingerprint:    "mock-p303-fp-claude",
		},
	}
	return cfg
}

func startP303Engine(
	t *testing.T,
	dataDir string,
	workDir string,
	spec *p303DriverSpec,
	clock *p303FakeClock,
	concCfg ConcurrencyConfig,
) *Engine {
	t.Helper()
	cfg := newP303Config(dataDir, workDir)

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      spec.newRunner,
		Now:               clock.Now,
		SchedulerInterval: 24 * time.Hour, // driven deterministically in tests
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.SetConcurrencyConfig(concCfg)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	eng.RecordHarnessAvailability(string(model.HarnessClaude), model.AvailabilityAvailable, "")
	return eng
}

func p303OwnerCaller() model.CallerIdentity {
	return model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-p303"}
}

func delegateP303Task(t *testing.T, eng *Engine, wsDir, taskID, title string) TaskDelegationResult {
	t.Helper()
	res, execErr := eng.DelegateTaskFork(context.Background(), p303OwnerCaller(), TaskDelegationRequest{
		ParentSegmentID: "main",
		TaskID:          taskID,
		Title:           title,
		Goal:            "Execute " + title,
		WorkspaceDir:    wsDir,
		Harness:         model.HarnessClaude,
		Model:           "claude-sonnet-4",
	})
	if execErr != nil {
		t.Fatalf("DelegateTaskFork(%s): %v", taskID, execErr)
	}
	if !res.Delegated || res.Segment == nil || res.Attempt == nil {
		t.Fatalf("DelegateTaskFork(%s) not delegated: %+v", taskID, res)
	}
	return res
}

func assertP303NoSlotLeaks(t *testing.T, eng *Engine) {
	t.Helper()
	snap := eng.ConcurrencySnapshot()
	if snap.TotalActiveTurns != 0 {
		t.Fatalf("expected 0 active turns after completion, got %d (active=%+v)", snap.TotalActiveTurns, snap.ActiveTurns)
	}
	if snap.Metrics.TotalAcquired != snap.Metrics.TotalReleased {
		t.Fatalf("slot leak detected: acquired=%d released=%d", snap.Metrics.TotalAcquired, snap.Metrics.TotalReleased)
	}
	sum := snap.Metrics.ReleasedBySuccess +
		snap.Metrics.ReleasedByError +
		snap.Metrics.ReleasedByCancelled +
		snap.Metrics.ReleasedByProcessExit +
		snap.Metrics.ReleasedByYield
	if sum != snap.Metrics.TotalReleased {
		t.Fatalf("release-reason sum mismatch: sum=%d total_released=%d (%+v)", sum, snap.Metrics.TotalReleased, snap.Metrics)
	}
}

func p303BoolPtr(b bool) *bool { return &b }

// =============================================================================
// 1. V3-03 Core Acceptance: Single Background Slot — Task A yields to wait ->
//    Task B runs & completes in that same slot -> A's process reclaimed ->
//    deliver A's result TWICE -> A resumes EXACTLY ONCE via original segment.
// =============================================================================

func TestP303_V303_SingleBackgroundSlotYieldAndDoubleDelivery(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsA := filepath.Join(base, "ws-a")
	wsB := filepath.Join(base, "ws-b")

	clock := newP303Clock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	spec := newP303DriverSpec(true, true)

	concCfg := DefaultConcurrencyConfig()
	concCfg.MaxBackgroundActiveTurns = 1 // V3-03: SINGLE background slot!
	concCfg.MaxIdleResidentProcesses = 2

	eng := startP303Engine(t, dataDir, filepath.Join(base, "ws-main"), spec, clock, concCfg)
	defer func() { _ = eng.Close() }()

	delA := delegateP303Task(t, eng, wsA, "task-a", "Task A (Yielder)")
	delB := delegateP303Task(t, eng, wsB, "task-b", "Task B (Runner)")
	segA := delA.Segment.SegmentID
	segB := delB.Segment.SegmentID

	// Configure Task A's turn 1 to block until we have verified Task B is queued
	// behind Task A on the single background slot, then register the WaitTicket
	// and yield the active slot via ErrTurnYielded.
	yieldGate := make(chan struct{})
	var regResp model.WaitTicketRegisterResponse
	var regErr error
	aEntered := spec.setAction("TASK_A_TURN1", p303PromptAction{
		onPromptFn: func(ctx context.Context, sessionID, text string) error {
			<-yieldGate
			regResp, regErr = eng.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
				TaskID:                delA.Task.ID,
				AttemptID:             delA.Attempt.ID,
				SegmentID:             segA,
				TargetKind:            model.WaitTargetExternalCheck,
				TargetRef:             "ci/check-42",
				ExpectedTargetVersion: "commit-v1",
				DeadlineAt:            clock.Now().Add(10 * time.Minute),
				Condition: model.WaitWakeupCondition{
					Kind:           model.WaitTargetExternalCheck,
					ExpectedStatus: "passed",
					Summary:        "wait for CI check-42 on commit-v1",
				},
				ResponsibilityNote:   "Resume Task A after CI check-42 passes on commit-v1",
				ResumePromptTemplate: "RESUME_A_TOKEN ticket={{ticket_id}} outcome={{outcome}} ver={{version}} payload={{payload}}",
			}, nil)
			if regErr != nil {
				return regErr
			}
			return ErrTurnYielded
		},
	})
	bEntered := spec.setAction("TASK_B_WORK", p303PromptAction{
		replyText: "task-b-finished-cleanly",
	})
	aResumeEntered := spec.setAction("RESUME_A_TOKEN", p303PromptAction{
		replyText: "task-a-resumed-and-finished",
	})

	// 1. Start Task A in the single background slot.
	subA, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: segA,
		Prompt:    "TASK_A_TURN1: trigger external CI check",
		Priority:  PriorityNormal,
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn(A): %v", err)
	}
	select {
	case <-aEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Task A to enter Turn 1")
	}

	// 2. Submit Task B while Task A occupies the single background slot -> B must queue.
	bQueuedCh := make(chan QueuedTurnInfo, 1)
	subB, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
		SegmentID: segB,
		Prompt:    "TASK_B_WORK: complete independent task while A waits",
		Priority:  PriorityNormal,
		OnQueued: func(info QueuedTurnInfo) {
			select {
			case bQueuedCh <- info:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn(B): %v", err)
	}
	select {
	case qInfo := <-bQueuedCh:
		if qInfo.WaitReason != WaitReasonBackgroundSlotsFull {
			t.Fatalf("expected WaitReasonBackgroundSlotsFull for B, got %q", qInfo.WaitReason)
		}
		if !slices.Contains(qInfo.BlockingSegmentIDs, segA) {
			t.Fatalf("expected segA (%s) in B blockers, got %v", segA, qInfo.BlockingSegmentIDs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Task B to queue behind Task A")
	}

	// 3. Release yieldGate: Task A persists responsibility FIRST, then yields its
	//    single background slot so Task B runs and completes immediately!
	close(yieldGate)

	_, aTurn1Err := subA.Wait(context.Background())
	if !errors.Is(aTurn1Err, ErrTurnYielded) {
		t.Fatalf("expected ErrTurnYielded for Task A turn 1, got %v", aTurn1Err)
	}
	if regErr != nil {
		t.Fatalf("RegisterAndYieldWait failed: %v", regErr)
	}
	if !regResp.SlotYielded || regResp.Ticket.Status != model.WaitTicketStatusArmed {
		t.Fatalf("expected armed + yielded ticket, got %+v", regResp)
	}
	if regResp.Ticket.ResponsibilitySavedAt.IsZero() || regResp.Ticket.SlotYieldedAt.IsZero() {
		t.Fatalf("expected persisted ResponsibilitySavedAt and SlotYieldedAt, got %+v", regResp.Ticket)
	}
	if regResp.Ticket.SlotYieldedAt.Before(regResp.Ticket.ResponsibilitySavedAt) {
		t.Fatalf("invariant violated: slot yielded (%v) before responsibility saved (%v)",
			regResp.Ticket.SlotYieldedAt, regResp.Ticket.ResponsibilitySavedAt)
	}

	// Verify Task B acquires that SAME single background slot and completes without
	// being blocked by Task A's wait!
	select {
	case <-bEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Task B failed to start after Task A yielded the single background slot")
	}
	bMsg, bErr := subB.Wait(context.Background())
	if bErr != nil {
		t.Fatalf("Task B failed: %v", bErr)
	}
	if !strings.Contains(bMsg.Text, "task-b-finished-cleanly") {
		t.Fatalf("unexpected Task B reply: %q", bMsg.Text)
	}
	snapAfterB := eng.ConcurrencySnapshot()
	if snapAfterB.Metrics.PeakBackgroundActiveTurns != 1 {
		t.Fatalf("expected PeakBackgroundActiveTurns == 1, got %d", snapAfterB.Metrics.PeakBackgroundActiveTurns)
	}
	if snapAfterB.Metrics.ReleasedByYield < 1 {
		t.Fatalf("expected ReleasedByYield >= 1, got %d", snapAfterB.Metrics.ReleasedByYield)
	}

	// Verify Task A is durably marked waiting in ManagedTask & SegmentNode.
	taskAState, ok, err := eng.store.GetTask(delA.Task.ID)
	if err != nil || !ok {
		t.Fatalf("GetTask(A): ok=%v err=%v", ok, err)
	}
	if taskAState.Status != "blocked" || !strings.Contains(taskAState.WaitingReason, regResp.Ticket.TicketID) {
		t.Fatalf("expected Task A blocked on %s, got status=%q reason=%q", regResp.Ticket.TicketID, taskAState.Status, taskAState.WaitingReason)
	}

	// 4. Reclaim Task A's idle ACP subprocess while A is waiting (D146 process
	//    residency reclamation) and verify ACPSessionID remains persisted.
	reapCfg := concCfg
	reapCfg.MaxIdleResidentProcesses = 0
	eng.SetConcurrencyConfig(reapCfg)
	if spec.aliveRunners.Load() != 0 {
		t.Fatalf("expected all idle ACP runners reclaimed after MaxIdleResidentProcesses=0, got %d alive", spec.aliveRunners.Load())
	}

	// 5. Deliver Task A's result TWICE (V3-03)!
	d1, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "rcpt-ci-42-1",
		TicketID:      regResp.Ticket.TicketID,
		TargetKind:    model.WaitTargetExternalCheck,
		TargetRef:     "ci/check-42",
		TargetVersion: "commit-v1",
		Status:        "passed",
		Summary:       "CI green on commit-v1",
		Payload:       "all-tests-green",
		Source:        "ci-webhook",
	})
	if err != nil {
		t.Fatalf("DeliverWaitResult #1: %v", err)
	}
	if !d1.Accepted || !d1.TriggeredWakeup || d1.Disposition != model.WaitEvidenceAcceptedWinner {
		t.Fatalf("expected first delivery accepted & wakeup triggered, got %+v", d1)
	}

	d2, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "rcpt-ci-42-1", // duplicate delivery of A's result!
		TicketID:      regResp.Ticket.TicketID,
		TargetKind:    model.WaitTargetExternalCheck,
		TargetRef:     "ci/check-42",
		TargetVersion: "commit-v1",
		Status:        "passed",
		Summary:       "CI green on commit-v1 (duplicate)",
		Payload:       "all-tests-green",
		Source:        "ci-webhook-retry",
	})
	if err != nil {
		t.Fatalf("DeliverWaitResult #2: %v", err)
	}
	if d2.Accepted || d2.TriggeredWakeup || !d2.Duplicate || d2.Disposition != model.WaitEvidenceDuplicate {
		t.Fatalf("expected second delivery ignored as duplicate evidence, got %+v", d2)
	}

	// 6. Wait for Task A's single resume turn to finish and assert V3-03 invariants.
	select {
	case <-aResumeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Task A to resume")
	}
	finalTicket, err := eng.AwaitWaitTicketResume(context.Background(), regResp.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume: %v", err)
	}
	if finalTicket.Status != model.WaitTicketStatusFulfilled {
		t.Fatalf("expected ticket fulfilled, got %s", finalTicket.Status)
	}
	if finalTicket.WakeupCount != 1 {
		t.Fatalf("expected WakeupCount == 1, got %d", finalTicket.WakeupCount)
	}
	if finalTicket.ResumeStatus != model.WaitResumeCompleted || finalTicket.ResumeTurnCount != 1 {
		t.Fatalf("expected ResumeStatus=completed ResumeTurnCount=1, got status=%s turns=%d",
			finalTicket.ResumeStatus, finalTicket.ResumeTurnCount)
	}
	if finalTicket.ResumeSegmentID != segA || finalTicket.ResumeMethod != acpclient.RestoreMethodResume {
		t.Fatalf("expected original segment %s restored via %s, got seg=%s method=%s",
			segA, acpclient.RestoreMethodResume, finalTicket.ResumeSegmentID, finalTicket.ResumeMethod)
	}
	if spec.restoreCalls.Load() < 1 {
		t.Fatalf("expected RestoreSession called after process reclaim, got %d", spec.restoreCalls.Load())
	}
	if got := spec.countFor("RESUME_A_TOKEN"); got != 1 {
		t.Fatalf("expected Task A resumed EXACTLY ONCE (1 prompt), got %d", got)
	}
	if finalTicket.DuplicateDeliveries != 1 || len(finalTicket.Evidence) != 2 {
		t.Fatalf("expected DuplicateDeliveries=1 and 2 evidence entries, got dup=%d len=%d (%+v)",
			finalTicket.DuplicateDeliveries, len(finalTicket.Evidence), finalTicket.Evidence)
	}

	// Verify durable ticket & turn counters.
	counters, err := eng.WaitTicketCounters()
	if err != nil {
		t.Fatalf("WaitTicketCounters: %v", err)
	}
	if counters.TicketsArmed != 1 || counters.TicketsYielded != 1 || counters.TicketsFulfilled != 1 ||
		counters.EffectiveWakeups != 1 || counters.ResumeTurnsCompleted != 1 ||
		counters.ResumeRestoredOriginal != 1 || counters.DuplicateReceiptsIgnored != 1 {
		t.Fatalf("unexpected durable counters: %+v", counters)
	}

	assertP303NoSlotLeaks(t, eng)
}

// =============================================================================
// 2. Process Reclamation + Checkpoint Fallback Resume (when driver lacks resume)
// =============================================================================

func TestP303_ProcessReclaimAndCheckpointFallbackResume(t *testing.T) {
	base := t.TempDir()
	clock := newP303Clock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	spec := newP303DriverSpec(false, false) // driver cannot resume or load -> must rotate via core-checkpoint!

	concCfg := DefaultConcurrencyConfig()
	concCfg.MaxBackgroundActiveTurns = 1
	concCfg.MaxIdleResidentProcesses = 2

	eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, concCfg)
	defer func() { _ = eng.Close() }()

	delA := delegateP303Task(t, eng, filepath.Join(base, "ws-a"), "task-ckpt", "Checkpoint Fallback Task")
	segA := delA.Segment.SegmentID

	// Run an initial confirmed turn so segA has history & lightweight checkpoint.
	if _, err := eng.ExecuteSegmentTurn(context.Background(), segA, "INITIAL_WORK_STEP"); err != nil {
		t.Fatalf("ExecuteSegmentTurn initial: %v", err)
	}

	// Register wait ticket (yielding active slot / marking process reclaimable).
	reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delA.Task.ID,
		AttemptID:             delA.Attempt.ID,
		SegmentID:             segA,
		TargetKind:            model.WaitTargetMasterInput,
		TargetRef:             "master-clarification-1",
		ExpectedTargetVersion: "q1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "CKPT_RESUME_TOKEN payload={{payload}}",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait: %v", err)
	}

	// Advance clock past IdleReapMinutes and reap segA's idle process.
	clock.Advance(15 * time.Minute)
	reaped := eng.ReapIdleSegmentSlots(clock.Now())
	if reaped < 1 {
		t.Fatalf("expected idle process reaped for segA, got reaped=%d", reaped)
	}
	if spec.aliveRunners.Load() != 0 {
		t.Fatalf("expected 0 alive runners after idle reap, got %d", spec.aliveRunners.Load())
	}

	// Deliver master's input -> since driver cannot resume, Core must seal segA
	// with core-checkpoint (0 summary model calls) and resume ONCE on rotated segment.
	promptsBefore := spec.totalPrompts.Load()
	_, err = eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg.Ticket.TicketID,
		TargetVersion: "q1",
		Status:        "answered",
		Payload:       "Use strict mode",
		Source:        "master-cli",
	})
	if err != nil {
		t.Fatalf("DeliverWaitResult: %v", err)
	}

	doneTicket, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume: %v", err)
	}
	if doneTicket.ResumeStatus != model.WaitResumeCompleted || doneTicket.ResumeTurnCount != 1 {
		t.Fatalf("expected completed resume turn=1, got %+v", doneTicket)
	}
	if doneTicket.ResumeMethod != "checkpoint_rotate" {
		t.Fatalf("expected ResumeMethod=checkpoint_rotate, got %q", doneTicket.ResumeMethod)
	}
	if doneTicket.ResumeSegmentID == "" || doneTicket.ResumeSegmentID == segA {
		t.Fatalf("expected rotated successor segment distinct from %s, got %q", segA, doneTicket.ResumeSegmentID)
	}
	// Verify zero extra summary model calls (only the 1 resume turn executed).
	if gotDelta := spec.totalPrompts.Load() - promptsBefore; gotDelta != 1 {
		t.Fatalf("expected exactly 1 prompt (0 summary model calls), got %d", gotDelta)
	}
	oldSeg, ok, err := eng.store.GetSegmentNode(segA)
	if err != nil || !ok || oldSeg.Status != model.SegmentStatusSealed || oldSeg.Handoff == nil || oldSeg.Handoff.Source != "core-checkpoint" {
		t.Fatalf("expected original segment sealed via core-checkpoint, got %+v", oldSeg)
	}

	counters, _ := eng.WaitTicketCounters()
	if counters.ResumeRotatedCheckpoint != 1 {
		t.Fatalf("expected ResumeRotatedCheckpoint == 1, got %d", counters.ResumeRotatedCheckpoint)
	}
	assertP303NoSlotLeaks(t, eng)
}

// =============================================================================
// 3. Result-Before-Registration Race (both TargetKey correlation & pending_arm)
// =============================================================================

func TestP303_ResultBeforeRegistrationRace(t *testing.T) {
	t.Run("TargetKey_EarlyDuplicateDelivery_SingleWakeup", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)

		concCfg := DefaultConcurrencyConfig()
		concCfg.MaxBackgroundActiveTurns = 1
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, concCfg)
		defer func() { _ = eng.Close() }()

		delA := delegateP303Task(t, eng, filepath.Join(base, "ws-a"), "task-early-key", "Early Key Waiter")
		segA := delA.Segment.SegmentID

		// Child task completes TWICE BEFORE parent registers the wait ticket!
		d1, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			ReceiptID:     "child-done-7",
			TargetKind:    model.WaitTargetChildTask,
			TargetRef:     "child-task-7",
			TargetVersion: "v3",
			Status:        "completed",
			Summary:       "child task 7 succeeded",
			Payload:       "artifact://diff-7",
		})
		if err != nil {
			t.Fatalf("DeliverWaitResult early #1: %v", err)
		}
		if !d1.BufferedEarly || d1.TriggeredWakeup || d1.Disposition != model.WaitEvidenceEarlyBuffered {
			t.Fatalf("expected early receipt buffered with 0 wakeups, got %+v", d1)
		}

		d2, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			ReceiptID:     "child-done-7",
			TargetKind:    model.WaitTargetChildTask,
			TargetRef:     "child-task-7",
			TargetVersion: "v3",
			Status:        "completed",
			Summary:       "child task 7 succeeded",
			Payload:       "artifact://diff-7",
		})
		if err != nil {
			t.Fatalf("DeliverWaitResult early #2: %v", err)
		}
		if !d2.BufferedEarly || !d2.Duplicate || d2.TriggeredWakeup {
			t.Fatalf("expected duplicate early receipt coalesced, got %+v", d2)
		}

		// Now parent registers the wait ticket: atomic pairing produces EXACTLY ONE wakeup!
		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                delA.Task.ID,
			AttemptID:             delA.Attempt.ID,
			SegmentID:             segA,
			TargetKind:            model.WaitTargetChildTask,
			TargetRef:             "child-task-7",
			ExpectedTargetVersion: "v3",
			DeadlineAt:            clock.Now().Add(10 * time.Minute),
			Condition:             model.WaitWakeupCondition{ExpectedStatus: "completed"},
			ResumePromptTemplate:  "EARLY_KEY_RESUME payload={{payload}}",
		}, nil)
		if err != nil {
			t.Fatalf("RegisterAndYieldWait: %v", err)
		}
		if !reg.PairedEarlyReceipt || !reg.TriggeredWakeup || reg.Ticket.Status != model.WaitTicketStatusFulfilled {
			t.Fatalf("expected atomic early pairing + single wakeup, got %+v", reg)
		}

		done, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil {
			t.Fatalf("AwaitWaitTicketResume: %v", err)
		}
		if done.WakeupCount != 1 || done.ResumeTurnCount != 1 || done.ResumeStatus != model.WaitResumeCompleted {
			t.Fatalf("expected exactly 1 wakeup & 1 resume turn, got %+v", done)
		}
		if got := spec.countContaining("EARLY_KEY_RESUME"); got != 1 {
			t.Fatalf("expected exactly 1 resume prompt, got %d", got)
		}
		if done.DuplicateDeliveries != 1 {
			t.Fatalf("expected DuplicateDeliveries == 1 from early duplicate, got %d", done.DuplicateDeliveries)
		}
		leftover, _ := eng.store.ListWaitEarlyReceipts()
		if len(leftover) != 0 {
			t.Fatalf("expected 0 leftover early receipts after pairing, got %d", len(leftover))
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("PreAllocatedPendingArm_StaleAndValidEarlyReceipts", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 12, 10, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)

		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		delA := delegateP303Task(t, eng, filepath.Join(base, "ws-a"), "task-early-pre", "Pre-Allocated Waiter")
		segA := delA.Segment.SegmentID

		// Step 1: Pre-allocate ticket ("先发号、后派发").
		prepared, err := eng.PrepareWaitTicket(model.WaitTicketRegisterRequest{
			TaskID:                delA.Task.ID,
			AttemptID:             delA.Attempt.ID,
			SegmentID:             segA,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "pr#99",
			ExpectedTargetVersion: "sha-v2",
			DeadlineAt:            clock.Now().Add(10 * time.Minute),
			Condition:             model.WaitWakeupCondition{ExpectedStatus: "approved"},
			ResumePromptTemplate:  "PRE_ARM_RESUME ver={{version}}",
		})
		if err != nil {
			t.Fatalf("PrepareWaitTicket: %v", err)
		}
		if prepared.Status != model.WaitTicketStatusPendingArm {
			t.Fatalf("expected pending_arm, got %s", prepared.Status)
		}

		// Step 2: Before arming completes, stale v1 arrives, then valid v2 arrives twice.
		_, err = eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			ReceiptID:     "rcpt-stale-v1",
			TicketID:      prepared.TicketID,
			TargetVersion: "sha-v1",
			Status:        "approved",
		})
		if err != nil {
			t.Fatalf("deliver stale v1: %v", err)
		}
		_, err = eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			ReceiptID:     "rcpt-valid-v2",
			TicketID:      prepared.TicketID,
			TargetVersion: "sha-v2",
			Status:        "approved",
			Summary:       "PR #99 approved on sha-v2",
		})
		if err != nil {
			t.Fatalf("deliver valid v2: %v", err)
		}
		_, err = eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			ReceiptID:     "rcpt-valid-v2-dup",
			TicketID:      prepared.TicketID,
			TargetVersion: "sha-v2",
			Status:        "approved",
			Summary:       "PR #99 approved on sha-v2",
		})
		if err != nil {
			t.Fatalf("deliver dup v2: %v", err)
		}

		// Step 3: Arm the ticket -> stale v1 rejected as evidence, valid v2 wins ONCE!
		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TicketID:              prepared.TicketID,
			SegmentID:             segA,
			ExpectedTargetVersion: "sha-v2",
		}, nil)
		if err != nil {
			t.Fatalf("RegisterAndYieldWait: %v", err)
		}
		if !reg.PairedEarlyReceipt || !reg.TriggeredWakeup || reg.Ticket.Outcome == nil || reg.Ticket.Outcome.TargetVersion != "sha-v2" {
			t.Fatalf("expected sha-v2 winner paired on arm, got %+v", reg)
		}

		done, err := eng.AwaitWaitTicketResume(context.Background(), prepared.TicketID)
		if err != nil {
			t.Fatalf("AwaitWaitTicketResume: %v", err)
		}
		if done.WakeupCount != 1 || done.ResumeTurnCount != 1 || done.StaleDeliveries != 1 {
			t.Fatalf("expected WakeupCount=1 ResumeTurnCount=1 StaleDeliveries=1, got %+v", done)
		}
		if got := spec.countContaining("PRE_ARM_RESUME ver=sha-v2"); got != 1 {
			t.Fatalf("expected exactly 1 resume for sha-v2, got %d", got)
		}
		assertP303NoSlotLeaks(t, eng)
	})
}

// =============================================================================
// 4. Competition Arbitration: Completion vs Timeout vs Cancel vs Stale/Expired
// =============================================================================

func TestP303_CompetitionArbitration_CompletionTimeoutCancelStale(t *testing.T) {
	base := t.TempDir()
	clock := newP303Clock(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC))
	spec := newP303DriverSpec(true, true)

	eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
	defer func() { _ = eng.Close() }()

	// --- Case A: Stale version & unmet condition ignored; valid completion wins over subsequent timeout & cancel ---
	del1 := delegateP303Task(t, eng, filepath.Join(base, "ws-1"), "task-comp-1", "Competition Completion Wins")
	reg1, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del1.Task.ID,
		SegmentID:             del1.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "build-101",
		ExpectedTargetVersion: "v2",
		DeadlineAt:            clock.Now().Add(5 * time.Minute),
		Condition: model.WaitWakeupCondition{
			ExpectedStatus: "passed",
			RequiredFields: map[string]string{"ci": "green"},
		},
		ResumePromptTemplate: "COMP1_RESUME",
	}, nil)
	if err != nil {
		t.Fatalf("reg1: %v", err)
	}

	// Stale version -> ignored as evidence only, stays armed.
	rStale, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg1.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
		Fields:        map[string]string{"ci": "green"},
	})
	if err != nil || rStale.Accepted || rStale.TriggeredWakeup || rStale.Disposition != model.WaitEvidenceStaleVersion {
		t.Fatalf("expected stale_version_ignored, got %+v err=%v", rStale, err)
	}

	// Unmet condition -> ignored as evidence only, stays armed.
	rUnmet, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg1.Ticket.TicketID,
		TargetVersion: "v2",
		Status:        "running",
		Fields:        map[string]string{"ci": "pending"},
	})
	if err != nil || rUnmet.Accepted || rUnmet.TriggeredWakeup || rUnmet.Disposition != model.WaitEvidenceConditionUnmet {
		t.Fatalf("expected condition_unmet, got %+v err=%v", rUnmet, err)
	}

	// Valid completion -> WINS!
	rWin, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "win-101",
		TicketID:      reg1.Ticket.TicketID,
		TargetVersion: "v2",
		Status:        "passed",
		Fields:        map[string]string{"ci": "green"},
	})
	if err != nil || !rWin.Accepted || !rWin.TriggeredWakeup {
		t.Fatalf("expected winning delivery, got %+v err=%v", rWin, err)
	}
	done1, err := eng.AwaitWaitTicketResume(context.Background(), reg1.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume(1): %v", err)
	}

	// Advance clock past deadline + run scheduler + attempt cancel + send late receipt -> NONE override fulfilled!
	clock.Advance(10 * time.Minute)
	if expired, err := eng.CheckDueWaitTickets(context.Background(), clock.Now()); err != nil || len(expired) != 0 {
		t.Fatalf("fulfilled ticket must not time out, got expired=%v err=%v", expired, err)
	}
	cRes, err := eng.CancelWaitTicket(reg1.Ticket.TicketID, "late_cancel")
	if err != nil || cRes.Cancelled || !cRes.AlreadyTerminal {
		t.Fatalf("cancel after completion must not override outcome, got %+v err=%v", cRes, err)
	}
	rLate, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "late-101",
		TicketID:      reg1.Ticket.TicketID,
		TargetVersion: "v2",
		Status:        "failed",
		Payload:       "late-override-attempt",
	})
	if err != nil || rLate.Accepted || rLate.TriggeredWakeup || rLate.Disposition != model.WaitEvidenceLateAfterClose {
		t.Fatalf("expected late_after_terminal_ignored, got %+v err=%v", rLate, err)
	}
	if done1.ResumeTurnCount != 1 || spec.countContaining("COMP1_RESUME") != 1 {
		t.Fatalf("expected exactly 1 resume turn for ticket 1, got turns=%d prompts=%d",
			done1.ResumeTurnCount, spec.countContaining("COMP1_RESUME"))
	}

	// --- Case B: Timeout wins over late/expired completion receipt ---
	del2 := delegateP303Task(t, eng, filepath.Join(base, "ws-2"), "task-comp-2", "Competition Timeout Wins")
	reg2, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del2.Task.ID,
		SegmentID:             del2.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "build-102",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(5 * time.Minute),
		Condition: model.WaitWakeupCondition{
			ExpectedStatus:  "passed",
			WakeupOnTimeout: p303BoolPtr(true),
		},
		ResumePromptTemplate: "COMP2_TIMEOUT_RESUME outcome={{outcome}}",
	}, nil)
	if err != nil {
		t.Fatalf("reg2: %v", err)
	}
	clock.Advance(6 * time.Minute)
	expired2, err := eng.CheckDueWaitTickets(context.Background(), clock.Now())
	if err != nil || len(expired2) != 1 || expired2[0].Status != model.WaitTicketStatusTimedOut {
		t.Fatalf("expected ticket 2 timed out, got %+v err=%v", expired2, err)
	}
	done2, err := eng.AwaitWaitTicketResume(context.Background(), reg2.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume(2): %v", err)
	}
	if done2.Outcome == nil || done2.Outcome.Kind != model.WaitOutcomeTimedOut || done2.ResumeTurnCount != 1 {
		t.Fatalf("expected single timeout wakeup resume, got %+v", done2)
	}
	// Late receipt arrives after timeout -> recorded as expired_ignored evidence ONLY!
	rLate2, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "expired-late-102",
		TicketID:      reg2.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || rLate2.Accepted || rLate2.TriggeredWakeup || rLate2.Disposition != model.WaitEvidenceExpiredReceipt {
		t.Fatalf("expected expired_ignored after timeout, got %+v err=%v", rLate2, err)
	}
	if spec.countContaining("COMP2_TIMEOUT_RESUME") != 1 {
		t.Fatalf("expected exactly 1 resume for timed-out ticket 2, got %d", spec.countContaining("COMP2_TIMEOUT_RESUME"))
	}

	// --- Case C: Expired receipt arriving after deadline BEFORE scheduler tick still loses to timeout ---
	del3 := delegateP303Task(t, eng, filepath.Join(base, "ws-3"), "task-comp-3", "Expired Before Tick")
	reg3, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del3.Task.ID,
		SegmentID:             del3.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "build-103",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(5 * time.Minute),
		Condition: model.WaitWakeupCondition{
			ExpectedStatus:  "passed",
			WakeupOnTimeout: p303BoolPtr(false),
		},
		ResumePromptTemplate: "COMP3_SHOULD_NOT_RUN",
	}, nil)
	if err != nil {
		t.Fatalf("reg3: %v", err)
	}
	clock.Advance(6 * time.Minute) // Do NOT call CheckDueWaitTickets yet!
	rExpBeforeTick, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg3.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || rExpBeforeTick.Accepted || !rExpBeforeTick.TimedOutOnDelivery || rExpBeforeTick.Disposition != model.WaitEvidenceExpiredReceipt {
		t.Fatalf("expected deadline to beat late receipt before scheduler tick, got %+v err=%v", rExpBeforeTick, err)
	}
	if rExpBeforeTick.Ticket == nil || rExpBeforeTick.Ticket.Status != model.WaitTicketStatusTimedOut || rExpBeforeTick.Ticket.WakeupCount != 0 {
		t.Fatalf("expected timed_out with 0 wakeups (WakeupOnTimeout=false), got %+v", rExpBeforeTick.Ticket)
	}
	if spec.countContaining("COMP3_SHOULD_NOT_RUN") != 0 {
		t.Fatalf("expected 0 turns for expired ticket 3")
	}

	// --- Case D: Concurrent race (8 goroutines competing completion, duplicates, timeout, cancel) ---
	del4 := delegateP303Task(t, eng, filepath.Join(base, "ws-4"), "task-comp-4", "Concurrent Race")
	reg4, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del4.Task.ID,
		SegmentID:             del4.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "build-race-104",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(1 * time.Second),
		ResumePromptTemplate:  "COMP4_RACE_RESUME",
	}, nil)
	if err != nil {
		t.Fatalf("reg4: %v", err)
	}

	startCh := make(chan struct{})
	var wg sync.WaitGroup
	var wakeupTriggers atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			resp, dErr := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
				ReceiptID:     fmt.Sprintf("race-rcpt-%d", idx),
				TicketID:      reg4.Ticket.TicketID,
				TargetVersion: "v1",
				Status:        "passed",
				Payload:       fmt.Sprintf("winner-%d", idx),
			})
			if dErr == nil && resp.TriggeredWakeup {
				wakeupTriggers.Add(1)
			}
		}(i)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startCh
		_, _ = eng.CancelWaitTicket(reg4.Ticket.TicketID, "concurrent_cancel")
	}()
	go func() {
		defer wg.Done()
		<-startCh
		_, _ = eng.CheckDueWaitTickets(context.Background(), clock.Now().Add(2*time.Second))
	}()
	close(startCh)
	wg.Wait()

	done4, err := eng.AwaitWaitTicketResume(context.Background(), reg4.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume(4): %v", err)
	}
	if !done4.Status.IsTerminal() || done4.Outcome == nil {
		t.Fatalf("expected single terminal outcome after race, got %+v", done4)
	}
	if done4.WakeupCount > 1 || done4.ResumeTurnCount > 1 || wakeupTriggers.Load() > 1 {
		t.Fatalf("race produced multiple wakeups/resumes: wakeupCount=%d resumeTurns=%d triggers=%d",
			done4.WakeupCount, done4.ResumeTurnCount, wakeupTriggers.Load())
	}
	if spec.countContaining("COMP4_RACE_RESUME") > 1 {
		t.Fatalf("expected at most 1 resume prompt in concurrent race, got %d", spec.countContaining("COMP4_RACE_RESUME"))
	}
	assertP303NoSlotLeaks(t, eng)
}

// =============================================================================
// 5. Model-Free Pending Judgment Preservation & Recovery Across Restart
// =============================================================================

func TestP303_ModelFreePendingJudgmentAndRecovery(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsMain := filepath.Join(base, "ws-main")
	wsA := filepath.Join(base, "ws-a")

	clock := newP303Clock(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
	spec1 := newP303DriverSpec(true, true)

	eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())
	delA := delegateP303Task(t, eng1, wsA, "task-nomodel", "No-Model Waiter")
	segA := delA.Segment.SegmentID

	reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delA.Task.ID,
		AttemptID:             delA.Attempt.ID,
		SegmentID:             segA,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "review-pr-55",
		ExpectedTargetVersion: "sha-55",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		Condition:             model.WaitWakeupCondition{RequireReasoning: true, Summary: "needs judgment when review arrives"},
		ResumePromptTemplate:  "NOMODEL_RESUME payload={{payload}}",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait: %v", err)
	}

	// Simulate no model available (e.g. disconnected / unauthenticated / offline).
	eng1.SetWaitResumeModelAvailable(false)

	promptsBefore := spec1.totalPrompts.Load()
	dResp, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "review-55-comment",
		TicketID:      reg.Ticket.TicketID,
		TargetVersion: "sha-55",
		Status:        "commented",
		Payload:       "Looks mostly good, please double check edge case",
		Ambiguous:     true,
	})
	if err != nil || !dResp.Accepted || !dResp.TriggeredWakeup {
		t.Fatalf("DeliverWaitResult: resp=%+v err=%v", dResp, err)
	}

	parked, err := eng1.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
	if err != nil {
		t.Fatalf("AwaitWaitTicketResume: %v", err)
	}
	if parked.ResumeStatus != model.WaitResumePendingJudgment {
		t.Fatalf("expected ResumeStatus=pending_judgment when no model available, got %s", parked.ResumeStatus)
	}
	if parked.PendingJudgmentID == "" || parked.ResumeTurnCount != 0 {
		t.Fatalf("expected PendingJudgmentID set and 0 turns, got %+v", parked)
	}
	if spec1.totalPrompts.Load() != promptsBefore {
		t.Fatalf("expected ZERO model prompts while model unavailable, got delta=%d", spec1.totalPrompts.Load()-promptsBefore)
	}
	judgments, err := eng1.ListWaitPendingJudgments(reg.Ticket.TicketID)
	if err != nil || len(judgments) != 1 || judgments[0].Status != model.WaitJudgmentPendingModel {
		t.Fatalf("expected 1 durable pending_model judgment, got %+v err=%v", judgments, err)
	}
	taskState, _, _ := eng1.store.GetTask(delA.Task.ID)
	if taskState.Status != "waiting_judge" {
		t.Fatalf("expected task status waiting_judge, got %q", taskState.Status)
	}

	// Close Engine 1 and restart Engine 2 with model STILL unavailable -> responsibility preserved, 0 turns!
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	spec2 := newP303DriverSpec(true, true)
	cfg2 := newP303Config(dataDir, wsMain)
	eng2, err := NewEngine(EngineOptions{
		Config:            cfg2,
		NewACPClient:      spec2.newRunner,
		Now:               clock.Now,
		SchedulerInterval: 24 * time.Hour,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine(2): %v", err)
	}
	eng2.SetWaitResumeModelAvailable(false) // still no model at startup!
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	eng2.RecordHarnessAvailability(string(model.HarnessClaude), model.AvailabilityAvailable, "")

	afterRestartTicket, ok, err := eng2.GetWaitTicket(reg.Ticket.TicketID)
	if err != nil || !ok || afterRestartTicket.ResumeStatus != model.WaitResumePendingJudgment {
		t.Fatalf("expected pending_judgment preserved across restart, got ok=%v err=%v ticket=%+v", ok, err, afterRestartTicket)
	}
	if spec2.totalPrompts.Load() != 0 {
		t.Fatalf("expected 0 prompts on restart while model unavailable, got %d", spec2.totalPrompts.Load())
	}

	// Now restore model availability and drain pending judgments -> resumes ONCE!
	eng2.SetWaitResumeModelAvailable(true)
	results, err := eng2.DrainPendingWaitJudgments(context.Background())
	if err != nil || len(results) != 1 || !results[0].ExecutedTurn {
		t.Fatalf("expected 1 pending judgment resumed once, got %+v err=%v", results, err)
	}
	resolvedTicket, _, _ := eng2.GetWaitTicket(reg.Ticket.TicketID)
	if resolvedTicket.ResumeStatus != model.WaitResumeCompleted || resolvedTicket.ResumeTurnCount != 1 {
		t.Fatalf("expected ResumeStatus=completed ResumeTurnCount=1, got %+v", resolvedTicket)
	}
	judgments2, _ := eng2.ListWaitPendingJudgments(reg.Ticket.TicketID)
	if len(judgments2) != 1 || judgments2[0].Status != model.WaitJudgmentResolved {
		t.Fatalf("expected judgment resolved, got %+v", judgments2)
	}
	if spec2.countContaining("NOMODEL_RESUME") != 1 {
		t.Fatalf("expected exactly 1 resume prompt after model restored, got %d", spec2.countContaining("NOMODEL_RESUME"))
	}
	counters, _ := eng2.WaitTicketCounters()
	if counters.PendingJudgmentsCreated != 1 || counters.PendingJudgmentsResolved != 1 {
		t.Fatalf("expected PendingJudgmentsCreated=1 Resolved=1, got %+v", counters)
	}
	assertP303NoSlotLeaks(t, eng2)
}

// =============================================================================
// 6. Crash / Restart Durability Across All 4 Breakpoints + Cancelled Never Resurrects
// =============================================================================

func TestP303_CrashAndRestartDurability_AllFourBreakpoints(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsMain := filepath.Join(base, "ws-main")
	clock := newP303Clock(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC))

	// ---- Boot 1: Create scenarios right up to each crash boundary ----
	spec1 := newP303DriverSpec(true, true)
	eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())

	// Scenario 1a (Before Registration — early receipt arrives BEFORE crash):
	delBeforeRegEarly := delegateP303Task(t, eng1, filepath.Join(base, "ws-1a"), "task-bp1a", "BP1a Early Receipt Before Restart")
	if _, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp1a-early-rcpt",
		TargetKind:    model.WaitTargetExternalCheck,
		TargetRef:     "bp1a-target",
		TargetVersion: "v1",
		Status:        "passed",
		Payload:       "arrived-before-crash-and-before-reg",
	}); err != nil {
		t.Fatalf("BP1a deliver early: %v", err)
	}

	// Scenario 1b (Before Registration — PrepareWaitTicket pending_arm BEFORE crash):
	delBeforeRegPrep := delegateP303Task(t, eng1, filepath.Join(base, "ws-1b"), "task-bp1b", "BP1b PendingArm Before Restart")
	prep1b, err := eng1.PrepareWaitTicket(model.WaitTicketRegisterRequest{
		TaskID:                delBeforeRegPrep.Task.ID,
		SegmentID:             delBeforeRegPrep.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp1b-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP1B_RESUME",
	})
	if err != nil {
		t.Fatalf("BP1b PrepareWaitTicket: %v", err)
	}

	// Scenario 2a (After Registration, Before Wakeup — armed ticket survives restart):
	delAfterReg := delegateP303Task(t, eng1, filepath.Join(base, "ws-2a"), "task-bp2a", "BP2a Armed Across Restart")
	reg2a, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delAfterReg.Task.ID,
		SegmentID:             delAfterReg.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp2a-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP2A_RESUME",
	}, nil)
	if err != nil {
		t.Fatalf("BP2a RegisterAndYieldWait: %v", err)
	}

	// Scenario 2b (Cancelled wait BEFORE restart — MUST NEVER resurrect!):
	delCancelled := delegateP303Task(t, eng1, filepath.Join(base, "ws-2b"), "task-bp2b", "BP2b Cancelled Wait")
	reg2b, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delCancelled.Task.ID,
		SegmentID:             delCancelled.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp2b-cancelled-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP2B_MUST_NEVER_RUN",
	}, nil)
	if err != nil {
		t.Fatalf("BP2b RegisterAndYieldWait: %v", err)
	}
	if cRes, err := eng1.CancelWaitTicket(reg2b.Ticket.TicketID, "master_cancelled"); err != nil || !cRes.Cancelled {
		t.Fatalf("BP2b CancelWaitTicket: %+v err=%v", cRes, err)
	}

	// Scenario 2c (Segment cancelled via CancelSegment — cancels ticket and NEVER resurrects!):
	delSegCancel := delegateP303Task(t, eng1, filepath.Join(base, "ws-2c"), "task-bp2c", "BP2c Segment Cancelled")
	reg2c, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delSegCancel.Task.ID,
		SegmentID:             delSegCancel.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp2c-seg-cancel-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP2C_MUST_NEVER_RUN",
	}, nil)
	if err != nil {
		t.Fatalf("BP2c RegisterAndYieldWait: %v", err)
	}
	if _, execErr := eng1.CancelSegment(p303OwnerCaller(), model.SegmentControlRequest{
		SegmentID: delSegCancel.Segment.SegmentID,
		Reason:    "owner_cancel_seg",
	}); execErr != nil {
		t.Fatalf("BP2c CancelSegment: %v", execErr)
	}

	// Scenario 2d (Downtime expiration — expires while Core is stopped):
	delDowntimeExp := delegateP303Task(t, eng1, filepath.Join(base, "ws-2d"), "task-bp2d", "BP2d Downtime Expiry")
	reg2d, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delDowntimeExp.Task.ID,
		SegmentID:             delDowntimeExp.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp2d-exp-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(5 * time.Minute),
		Condition:             model.WaitWakeupCondition{WakeupOnTimeout: p303BoolPtr(false)},
		ResumePromptTemplate:  "BP2D_MUST_NOT_RUN",
	}, nil)
	if err != nil {
		t.Fatalf("BP2d RegisterAndYieldWait: %v", err)
	}

	// Scenario 3 (After Wakeup Committed, BEFORE Resume Runs — freeze autoResume):
	delAfterWake := delegateP303Task(t, eng1, filepath.Join(base, "ws-3"), "task-bp3", "BP3 Woken Before Crash")
	reg3, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delAfterWake.Task.ID,
		SegmentID:             delAfterWake.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp3-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP3_WAKEUP_RESUME",
	}, nil)
	if err != nil {
		t.Fatalf("BP3 RegisterAndYieldWait: %v", err)
	}
	eng1.SetWaitTicketAutoResume(false)
	d3, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp3-rcpt",
		TicketID:      reg3.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || !d3.TriggeredWakeup || d3.Ticket.ResumeStatus != model.WaitResumePending {
		t.Fatalf("BP3 DeliverWaitResult: %+v err=%v", d3, err)
	}

	// Scenario 4 (After Wakeup AND Resume Completed — MUST NOT re-run after restart!):
	delCompleted := delegateP303Task(t, eng1, filepath.Join(base, "ws-4"), "task-bp4", "BP4 Completed Before Crash")
	eng1.SetWaitTicketAutoResume(true)
	reg4, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delCompleted.Task.ID,
		SegmentID:             delCompleted.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp4-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "BP4_COMPLETED_RESUME",
	}, nil)
	if err != nil {
		t.Fatalf("BP4 RegisterAndYieldWait: %v", err)
	}
	if _, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp4-rcpt",
		TicketID:      reg4.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	}); err != nil {
		t.Fatalf("BP4 DeliverWaitResult: %v", err)
	}
	done4BeforeRestart, err := eng1.AwaitWaitTicketResume(context.Background(), reg4.Ticket.TicketID)
	if err != nil || done4BeforeRestart.ResumeStatus != model.WaitResumeCompleted || done4BeforeRestart.ResumeTurnCount != 1 {
		t.Fatalf("BP4 pre-restart resume failed: %+v err=%v", done4BeforeRestart, err)
	}

	// Simulate Crash / Restart (advance clock 10m during downtime so BP2d expires!).
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	clock.Advance(10 * time.Minute)

	// ---- Boot 2: Restart Core on the exact same bbolt DB & segment history ----
	spec2 := newP303DriverSpec(true, true)
	bp3Entered := spec2.setAction("BP3_WAKEUP_RESUME", p303PromptAction{replyText: "bp3-finished-after-restart"})
	eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
	defer func() { _ = eng2.Close() }()

	// Verify BP3 (woken before crash) automatically resumed ONCE on startup!
	select {
	case <-bp3Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("BP3 failed to resume automatically after restart")
	}
	done3, err := eng2.AwaitWaitTicketResume(context.Background(), reg3.Ticket.TicketID)
	if err != nil || done3.ResumeStatus != model.WaitResumeCompleted || done3.ResumeTurnCount != 1 {
		t.Fatalf("BP3 post-restart state invalid: %+v err=%v", done3, err)
	}
	if spec2.countContaining("BP3_WAKEUP_RESUME") != 1 {
		t.Fatalf("BP3 expected exactly 1 resume prompt after restart, got %d", spec2.countContaining("BP3_WAKEUP_RESUME"))
	}

	// Verify BP4 (already completed before restart) ran ZERO times after restart,
	// and a duplicate delivery after restart is evidence only!
	if spec2.countContaining("BP4_COMPLETED_RESUME") != 0 {
		t.Fatalf("BP4 already completed before restart must run 0 times after restart, got %d", spec2.countContaining("BP4_COMPLETED_RESUME"))
	}
	dupAfterRestart, err := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp4-rcpt",
		TicketID:      reg4.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || dupAfterRestart.Accepted || dupAfterRestart.TriggeredWakeup || dupAfterRestart.Disposition != model.WaitEvidenceDuplicate {
		t.Fatalf("BP4 post-restart duplicate expected duplicate_ignored, got %+v err=%v", dupAfterRestart, err)
	}
	if spec2.countContaining("BP4_COMPLETED_RESUME") != 0 {
		t.Fatalf("BP4 duplicate delivery after restart must trigger 0 turns")
	}

	// Verify BP1a (early receipt survived restart -> registration pairs atomically ONCE!):
	reg1a, err := eng2.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                delBeforeRegEarly.Task.ID,
		SegmentID:             delBeforeRegEarly.Segment.SegmentID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "bp1a-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(20 * time.Minute),
		ResumePromptTemplate:  "BP1A_RESUME",
	}, nil)
	if err != nil || !reg1a.PairedEarlyReceipt || !reg1a.TriggeredWakeup {
		t.Fatalf("BP1a failed to pair durable early receipt after restart: %+v err=%v", reg1a, err)
	}
	done1a, err := eng2.AwaitWaitTicketResume(context.Background(), reg1a.Ticket.TicketID)
	if err != nil || done1a.ResumeStatus != model.WaitResumeCompleted || done1a.ResumeTurnCount != 1 {
		t.Fatalf("BP1a expected 1 completed resume turn, got %+v err=%v", done1a, err)
	}

	// Verify BP1b (pending_arm promoted to armed on restart -> delivering result resumes ONCE!):
	t1b, ok, _ := eng2.GetWaitTicket(prep1b.TicketID)
	if !ok || t1b.Status != model.WaitTicketStatusArmed {
		t.Fatalf("BP1b expected promoted to armed on restart, got ok=%v status=%s", ok, t1b.Status)
	}
	if _, err := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      prep1b.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	}); err != nil {
		t.Fatalf("BP1b DeliverWaitResult: %v", err)
	}
	done1b, err := eng2.AwaitWaitTicketResume(context.Background(), prep1b.TicketID)
	if err != nil || done1b.ResumeStatus != model.WaitResumeCompleted || done1b.ResumeTurnCount != 1 {
		t.Fatalf("BP1b expected 1 completed resume turn, got %+v err=%v", done1b, err)
	}

	// Verify BP2a (armed survived restart -> deliver result TWICE -> resumes ONCE!):
	t2a, ok, _ := eng2.GetWaitTicket(reg2a.Ticket.TicketID)
	if !ok || t2a.Status != model.WaitTicketStatusArmed {
		t.Fatalf("BP2a expected armed after restart, got ok=%v status=%s", ok, t2a.Status)
	}
	d2a1, _ := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp2a-rcpt",
		TicketID:      reg2a.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	d2a2, _ := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		ReceiptID:     "bp2a-rcpt",
		TicketID:      reg2a.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if !d2a1.Accepted || d2a2.Accepted || d2a2.TriggeredWakeup {
		t.Fatalf("BP2a double delivery after restart invalid: d1=%+v d2=%+v", d2a1, d2a2)
	}
	done2a, err := eng2.AwaitWaitTicketResume(context.Background(), reg2a.Ticket.TicketID)
	if err != nil || done2a.ResumeStatus != model.WaitResumeCompleted || done2a.ResumeTurnCount != 1 {
		t.Fatalf("BP2a expected 1 resume turn after restart, got %+v err=%v", done2a, err)
	}

	// Verify BP2b & BP2c (cancelled waits NEVER resurrect after restart even on late receipt!):
	for _, tc := range []struct {
		name     string
		ticketID string
		token    string
	}{
		{"BP2b", reg2b.Ticket.TicketID, "BP2B_MUST_NEVER_RUN"},
		{"BP2c", reg2c.Ticket.TicketID, "BP2C_MUST_NEVER_RUN"},
	} {
		tk, ok, _ := eng2.GetWaitTicket(tc.ticketID)
		if !ok || tk.Status != model.WaitTicketStatusCancelled {
			t.Fatalf("%s expected cancelled after restart, got ok=%v status=%s", tc.name, ok, tk.Status)
		}
		late, err := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      tc.ticketID,
			TargetVersion: "v1",
			Status:        "passed",
		})
		if err != nil || late.Accepted || late.TriggeredWakeup || late.Disposition != model.WaitEvidenceCancelledTicket {
			t.Fatalf("%s late delivery on cancelled ticket must be evidence only, got %+v err=%v", tc.name, late, err)
		}
		if spec2.countContaining(tc.token) != 0 {
			t.Fatalf("%s cancelled wait resurrected!", tc.name)
		}
	}

	// Verify BP2d (expired during downtime -> late delivery is expired_ignored evidence only!):
	t2d, ok, _ := eng2.GetWaitTicket(reg2d.Ticket.TicketID)
	if !ok || t2d.Status != model.WaitTicketStatusTimedOut {
		t.Fatalf("BP2d expected timed_out on startup reconcile, got ok=%v status=%s", ok, t2d.Status)
	}
	late2d, err := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg2d.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || late2d.Accepted || late2d.TriggeredWakeup || late2d.Disposition != model.WaitEvidenceExpiredReceipt {
		t.Fatalf("BP2d late delivery expected expired_ignored, got %+v err=%v", late2d, err)
	}
	if spec2.countContaining("BP2D_MUST_NOT_RUN") != 0 {
		t.Fatalf("BP2d expired ticket must not execute turn")
	}

	// Verify durable counters survived across Boot 1 + Boot 2!
	counters, err := eng2.WaitTicketCounters()
	if err != nil {
		t.Fatalf("WaitTicketCounters: %v", err)
	}
	if counters.TicketsFulfilled < 5 || counters.TicketsCancelled < 2 || counters.TicketsTimedOut < 1 ||
		counters.ResumeTurnsCompleted < 5 || counters.DuplicateReceiptsIgnored < 2 || counters.ExpiredReceiptsIgnored < 1 {
		t.Fatalf("unexpected durable counters across restarts: %+v", counters)
	}
	assertP303NoSlotLeaks(t, eng2)
}

// =============================================================================
// 7. On-Disk Wakeup Confirmation Deduplication (Crash right after turn wrote reply)
// =============================================================================

func TestP303_RestartAfterDiskReplyBeforeTicketComplete_ZeroDuplicateTurns(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsMain := filepath.Join(base, "ws-main")
	clock := newP303Clock(time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC))

	spec1 := newP303DriverSpec(true, true)
	eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())

	del := delegateP303Task(t, eng1, filepath.Join(base, "ws-dedup"), "task-disk-dedup", "Disk Dedup Task")
	segID := del.Segment.SegmentID

	eng1.SetWaitTicketAutoResume(false)
	reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del.Task.ID,
		SegmentID:             segID,
		TargetKind:            model.WaitTargetExternalCheck,
		TargetRef:             "disk-dedup-target",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(30 * time.Minute),
		ResumePromptTemplate:  "DISK_DEDUP_SHOULD_NOT_DUPLICATE",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait: %v", err)
	}
	dResp, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "passed",
	})
	if err != nil || !dResp.TriggeredWakeup {
		t.Fatalf("DeliverWaitResult: %+v err=%v", dResp, err)
	}

	// Simulate crash AFTER ClaimWaitTicketResumeAtomic AND after the segment doc
	// already received both the wakeup marker and Dot's reply, BEFORE
	// CompleteWaitTicketResumeAtomic could commit to bbolt!
	claimed, ok, err := eng1.store.ClaimWaitTicketResumeAtomic(reg.Ticket.TicketID, dResp.Ticket.WakeupID)
	if err != nil || !ok {
		t.Fatalf("ClaimWaitTicketResumeAtomic: ok=%v err=%v", ok, err)
	}
	node, _, err := eng1.store.ResolveSegmentOrRef(segID)
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef: %v", err)
	}
	if _, err := eng1.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      waitWakeupMarker(claimed.WakeupID) + " resumed",
		SegmentID: segID,
	}); err != nil {
		t.Fatalf("append marker: %v", err)
	}
	dotReply, err := eng1.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
		Speaker:       model.SpeakerDot,
		Text:          "confirmed-reply-before-crash",
		SegmentID:     segID,
		ResultSummary: waitWakeupConfirmTag(claimed.WakeupID),
	})
	if err != nil {
		t.Fatalf("append dot reply: %v", err)
	}

	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	// Restart Core: startup reconciliation must detect dotReply on disk, mark
	// ResumeStatus=completed, and run ZERO duplicate model turns!
	spec2 := newP303DriverSpec(true, true)
	eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
	defer func() { _ = eng2.Close() }()

	reconciled, found, err := eng2.GetWaitTicket(reg.Ticket.TicketID)
	if err != nil || !found {
		t.Fatalf("GetWaitTicket: found=%v err=%v", found, err)
	}
	if reconciled.ResumeStatus != model.WaitResumeCompleted || reconciled.ResumeMsgID != dotReply.ID || reconciled.ResumeTurnCount != 1 {
		t.Fatalf("expected disk-reconciled completed ticket with msg=%s, got %+v", dotReply.ID, reconciled)
	}
	if spec2.totalPrompts.Load() != 0 {
		t.Fatalf("expected 0 duplicate model prompts on restart after disk reply, got %d", spec2.totalPrompts.Load())
	}
	assertP303NoSlotLeaks(t, eng2)
}

// =============================================================================
// 8. CancelTaskManaged Automatically Cancels Bound WaitTickets (No Resurrection)
// =============================================================================

func TestP303_CancelTaskManaged_CancelsBoundWaitTickets(t *testing.T) {
	base := t.TempDir()
	clock := newP303Clock(time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC))
	spec := newP303DriverSpec(true, true)

	eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
	defer func() { _ = eng.Close() }()

	del := delegateP303Task(t, eng, filepath.Join(base, "ws-cancel"), "task-cancel-wt", "Task Cancel Waiter")
	reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
		TaskID:                del.Task.ID,
		SegmentID:             del.Segment.SegmentID,
		TargetKind:            model.WaitTargetChildTask,
		TargetRef:             "subtask-99",
		ExpectedTargetVersion: "v1",
		DeadlineAt:            clock.Now().Add(20 * time.Minute),
		ResumePromptTemplate:  "CANCEL_TASK_SHOULD_NEVER_RUN",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait: %v", err)
	}

	cancelledTask, execErr := eng.CancelTaskManaged(context.Background(), p303OwnerCaller(), del.Task.ID, model.TaskCancelRequest{
		Reason: "master_aborted_task",
	})
	if execErr != nil || cancelledTask.Status != "cancelled" {
		t.Fatalf("CancelTaskManaged: status=%q err=%v", cancelledTask.Status, execErr)
	}

	tk, ok, _ := eng.GetWaitTicket(reg.Ticket.TicketID)
	if !ok || tk.Status != model.WaitTicketStatusCancelled {
		t.Fatalf("expected wait ticket cancelled when owning task cancelled, got ok=%v status=%s", ok, tk.Status)
	}

	late, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
		TicketID:      reg.Ticket.TicketID,
		TargetVersion: "v1",
		Status:        "completed",
	})
	if err != nil || late.Accepted || late.TriggeredWakeup || late.Disposition != model.WaitEvidenceCancelledTicket {
		t.Fatalf("expected cancelled_ticket_ignored after task cancel, got %+v err=%v", late, err)
	}
	if spec.countContaining("CANCEL_TASK_SHOULD_NEVER_RUN") != 0 {
		t.Fatalf("cancelled task's wait ticket must never trigger a resume turn")
	}
	assertP303NoSlotLeaks(t, eng)
}

// =============================================================================
// 9. Gemini App Review Regressions (PR #78 round 1: 3 blocking + 1 non-blocking)
// =============================================================================

func TestP303_ReviewRegressions_GeminiApp(t *testing.T) {
	t.Run("EarlyReceiptDedupIncludesFields", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		del := delegateP303Task(t, eng, filepath.Join(base, "ws-fields"), "task-fields-early", "Early Fields Waiter")

		// Two early receipts WITHOUT ReceiptID, identical except for Fields!
		d1, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TargetKind:    model.WaitTargetExternalCheck,
			TargetRef:     "ci/fields-check",
			TargetVersion: "v1",
			Status:        "update",
			Fields:        map[string]string{"ci": "pending"},
		})
		if err != nil || !d1.BufferedEarly || d1.Duplicate {
			t.Fatalf("early #1 expected buffered non-dup, got %+v err=%v", d1, err)
		}
		d2, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TargetKind:    model.WaitTargetExternalCheck,
			TargetRef:     "ci/fields-check",
			TargetVersion: "v1",
			Status:        "update",
			Fields:        map[string]string{"ci": "green"},
		})
		if err != nil || !d2.BufferedEarly || d2.Duplicate {
			t.Fatalf("early #2 with different Fields must NOT be dropped as duplicate, got %+v err=%v", d2, err)
		}

		// Register wait ticket requiring Fields["ci"] == "green" -> must pair & wake ONCE!
		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             del.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "ci/fields-check",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(10 * time.Minute),
			Condition: model.WaitWakeupCondition{
				ExpectedStatus: "update",
				RequiredFields: map[string]string{"ci": "green"},
			},
			ResumePromptTemplate: "FIELDS_EARLY_RESUME",
		}, nil)
		if err != nil || !reg.PairedEarlyReceipt || !reg.TriggeredWakeup || reg.Ticket.Status != model.WaitTicketStatusFulfilled {
			t.Fatalf("expected early receipt with ci=green to pair and trigger wakeup, got %+v err=%v", reg, err)
		}

		done, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || done.ResumeStatus != model.WaitResumeCompleted || done.ResumeTurnCount != 1 {
			t.Fatalf("expected 1 completed resume turn, got %+v err=%v", done, err)
		}
		if spec.countContaining("FIELDS_EARLY_RESUME") != 1 {
			t.Fatalf("expected exactly 1 resume prompt, got %d", spec.countContaining("FIELDS_EARLY_RESUME"))
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("ReYieldDuringResumeMarksOldTicketCompletedNoDuplicateOnRestart", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 18, 10, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(true, true)
		concCfg := DefaultConcurrencyConfig()
		concCfg.MaxBackgroundActiveTurns = 1
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, concCfg)

		del := delegateP303Task(t, eng1, filepath.Join(base, "ws-reyield"), "task-reyield", "Chained Waiter")
		segID := del.Segment.SegmentID

		var ticket2ID string
		spec1.setAction("CHAIN_RESUME_STEP1", p303PromptAction{
			onPromptFn: func(ctx context.Context, sessionID, text string) error {
				reg2, rErr := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
					TaskID:                del.Task.ID,
					SegmentID:             segID,
					TargetKind:            model.WaitTargetExternalCheck,
					TargetRef:             "step-2-check",
					ExpectedTargetVersion: "v2",
					DeadlineAt:            clock.Now().Add(30 * time.Minute),
					ResumePromptTemplate:  "CHAIN_RESUME_STEP2",
				}, nil)
				if rErr != nil {
					return rErr
				}
				ticket2ID = reg2.Ticket.TicketID
				return ErrTurnYielded
			},
		})

		reg1, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "step-1-check",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "CHAIN_RESUME_STEP1",
		}, nil)
		if err != nil {
			t.Fatalf("reg1: %v", err)
		}

		// Deliver step-1 result -> resumed turn registers ticket2 and yields via ErrTurnYielded!
		if _, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg1.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver step-1: %v", err)
		}

		done1, err := eng1.AwaitWaitTicketResume(context.Background(), reg1.Ticket.TicketID)
		if err != nil {
			t.Fatalf("AwaitWaitTicketResume(1): %v", err)
		}
		if done1.ResumeStatus != model.WaitResumeCompleted || done1.ResumeTurnCount != 1 {
			t.Fatalf("old ticket 1 must be marked completed after re-yield, got %+v", done1)
		}
		if ticket2ID == "" {
			t.Fatal("expected ticket 2 registered during ticket 1's resumed turn")
		}
		// Ensure ticket 1 completion did NOT clear ticket 2's WaitingReason!
		taskState, _, _ := eng1.store.GetTask(del.Task.ID)
		if taskState.Status != "blocked" || !strings.Contains(taskState.WaitingReason, ticket2ID) {
			t.Fatalf("expected task still blocked on %s, got status=%q reason=%q", ticket2ID, taskState.Status, taskState.WaitingReason)
		}
		assertP303NoSlotLeaks(t, eng1)

		// Restart Core: ticket 1 MUST NOT re-dispatch; ticket 2 stays armed and resumes ONCE when delivered!
		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}
		spec2 := newP303DriverSpec(true, true)
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, concCfg)
		defer func() { _ = eng2.Close() }()

		if spec2.countContaining("CHAIN_RESUME_STEP1") != 0 {
			t.Fatalf("re-yielded old ticket 1 must NOT re-dispatch after restart, got %d prompts", spec2.countContaining("CHAIN_RESUME_STEP1"))
		}
		t2, ok, _ := eng2.GetWaitTicket(ticket2ID)
		if !ok || t2.Status != model.WaitTicketStatusArmed {
			t.Fatalf("expected ticket 2 armed after restart, got ok=%v status=%s", ok, t2.Status)
		}
		if _, err := eng2.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      ticket2ID,
			TargetVersion: "v2",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver step-2: %v", err)
		}
		done2, err := eng2.AwaitWaitTicketResume(context.Background(), ticket2ID)
		if err != nil || done2.ResumeStatus != model.WaitResumeCompleted || done2.ResumeTurnCount != 1 {
			t.Fatalf("expected ticket 2 completed once after restart, got %+v err=%v", done2, err)
		}
		if spec2.countContaining("CHAIN_RESUME_STEP2") != 1 {
			t.Fatalf("expected exactly 1 step-2 prompt, got %d", spec2.countContaining("CHAIN_RESUME_STEP2"))
		}
		assertP303NoSlotLeaks(t, eng2)
	})

	t.Run("DiskConfirmRequiresBoundWakeupID", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 18, 20, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(true, true)
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())

		del := delegateP303Task(t, eng1, filepath.Join(base, "ws-bound"), "task-bound-wakeup", "Bound Wakeup Confirm")
		segID := del.Segment.SegmentID

		eng1.SetWaitTicketAutoResume(false)
		reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "bound-wakeup-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "BOUND_WAKEUP_MUST_RUN",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}
		dResp, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		})
		if err != nil || !dResp.TriggeredWakeup {
			t.Fatalf("deliver: %+v err=%v", dResp, err)
		}

		// Write the system wakeup marker (simulating a transient failure before Dot reply)
		// followed by an UNRELATED SpeakerDot message (missing wait_wakeup=<wakeupID>)!
		node, _, err := eng1.store.ResolveSegmentOrRef(segID)
		if err != nil {
			t.Fatalf("ResolveSegmentOrRef: %v", err)
		}
		if _, err := eng1.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Text:      waitWakeupMarker(dResp.Ticket.WakeupID) + " transient attempt",
			SegmentID: segID,
		}); err != nil {
			t.Fatalf("append system marker: %v", err)
		}
		if _, err := eng1.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
			Speaker:       model.SpeakerDot,
			Text:          "unrelated dot message from another turn",
			SegmentID:     segID,
			ResultSummary: "tools: other_tool",
		}); err != nil {
			t.Fatalf("append unrelated dot message: %v", err)
		}

		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}

		// Restart Core: the unrelated SpeakerDot message MUST NOT falsely confirm
		// this wakeup — Core must execute the resume turn ONCE and tag its real Dot reply!
		spec2 := newP303DriverSpec(true, true)
		entered := spec2.setAction("BOUND_WAKEUP_MUST_RUN", p303PromptAction{replyText: "real-bound-wakeup-reply"})
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng2.Close() }()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("unrelated SpeakerDot message falsely skipped wakeup resume on restart!")
		}
		done, err := eng2.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || done.ResumeStatus != model.WaitResumeCompleted || done.ResumeTurnCount != 1 {
			t.Fatalf("expected bound wakeup resumed once, got %+v err=%v", done, err)
		}
		// Verify the confirmed reply written by ExecuteSegmentTurn carries the exact wakeup tag!
		if confirmed, msgID := eng2.hasConfirmedWaitWakeupOnDisk(done); !confirmed || msgID != done.ResumeMsgID {
			t.Fatalf("expected disk confirmation bound to exact msgID=%s, got confirmed=%v msgID=%s", done.ResumeMsgID, confirmed, msgID)
		}
		assertP303NoSlotLeaks(t, eng2)
	})

	t.Run("PendingArmPromotionSyncsCheckpointAndCancelClearsSegmentWaitingReason", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(true, true)
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())
		del := delegateP303Task(t, eng1, filepath.Join(base, "ws-sync"), "task-sync-wait", "Sync Waiter")
		segID := del.Segment.SegmentID

		prep, err := eng1.PrepareWaitTicket(model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "sync-check-1",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResponsibilityNote:    "sync waiting reason check",
		})
		if err != nil {
			t.Fatalf("PrepareWaitTicket: %v", err)
		}
		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}

		// Restart -> pending_arm promotes to armed AND syncs SegmentNode + ManagedTask WaitingReason!
		spec2 := newP303DriverSpec(true, true)
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng2.Close() }()

		segAfterPromo, ok, _ := eng2.store.GetSegmentNode(segID)
		if !ok || !strings.Contains(segAfterPromo.WaitingReason, prep.TicketID) || segAfterPromo.Checkpoint == nil {
			t.Fatalf("expected SegmentNode WaitingReason & Checkpoint synced on pending_arm promotion, got %+v", segAfterPromo)
		}
		taskAfterPromo, ok, _ := eng2.store.GetTask(del.Task.ID)
		if !ok || taskAfterPromo.Status != "blocked" || !strings.Contains(taskAfterPromo.WaitingReason, prep.TicketID) {
			t.Fatalf("expected ManagedTask blocked with ticket WaitingReason on promotion, got %+v", taskAfterPromo)
		}

		// CancelWaitTicket -> clears BOTH ManagedTask.WaitingReason AND SegmentNode.WaitingReason!
		if _, err := eng2.CancelWaitTicket(prep.TicketID, "owner_cancel"); err != nil {
			t.Fatalf("CancelWaitTicket: %v", err)
		}
		segAfterCancel, _, _ := eng2.store.GetSegmentNode(segID)
		if segAfterCancel.WaitingReason != "" {
			t.Fatalf("expected SegmentNode.WaitingReason cleared on CancelWaitTicket, got %q", segAfterCancel.WaitingReason)
		}
		taskAfterCancel, _, _ := eng2.store.GetTask(del.Task.ID)
		if taskAfterCancel.WaitingReason != "" {
			t.Fatalf("expected ManagedTask.WaitingReason cleared on CancelWaitTicket, got %q", taskAfterCancel.WaitingReason)
		}
		assertP303NoSlotLeaks(t, eng2)
	})
}

// =============================================================================
// 10. Margo Review Regressions (PR #78 round 1: 7 medium + 2 low)
// =============================================================================

func TestP303_ReviewRegressions_Margo(t *testing.T) {
	t.Run("CallerCtxCancelPreservesPendingJudgment", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		concCfg := DefaultConcurrencyConfig()
		concCfg.MaxBackgroundActiveTurns = 1
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, concCfg)
		defer func() { _ = eng.Close() }()

		delA := delegateP303Task(t, eng, filepath.Join(base, "ws-a"), "task-caller-ctx-a", "Caller Ctx Waiter")
		delB := delegateP303Task(t, eng, filepath.Join(base, "ws-b"), "task-caller-ctx-b", "Slot Blocker")

		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                delA.Task.ID,
			SegmentID:             delA.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "ctx-cancel-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "CALLER_CTX_MUST_SURVIVE",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}

		// Park as pending_judgment while model is unavailable.
		eng.SetWaitResumeModelAvailable(false)
		if _, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		parked, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || parked.ResumeStatus != model.WaitResumePendingJudgment {
			t.Fatalf("expected pending_judgment, got %+v err=%v", parked, err)
		}

		// Restore model, then call DrainPendingWaitJudgments with an ALREADY-cancelled ctx!
		eng.SetWaitResumeModelAvailable(true)
		preCanceled, preCancelFn := context.WithCancel(context.Background())
		preCancelFn()
		if _, err := eng.DrainPendingWaitJudgments(preCanceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		tk1, _, _ := eng.GetWaitTicket(reg.Ticket.TicketID)
		if tk1.ResumeStatus != model.WaitResumePendingJudgment {
			t.Fatalf("pre-cancelled caller ctx must NOT mark ticket skipped, got %s", tk1.ResumeStatus)
		}

		// Now occupy the single bg slot with Task B and cancel caller ctx WHILE ResumeWaitTicket is queued!
		blockB := make(chan struct{})
		bEntered := spec.setAction("BLOCK_B_FOR_CTX", p303PromptAction{blockCh: blockB})
		subB, err := eng.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: delB.Segment.SegmentID,
			Prompt:    "BLOCK_B_FOR_CTX",
		})
		if err != nil {
			t.Fatalf("SubmitSegmentTurn(B): %v", err)
		}
		<-bEntered

		qCtx, qCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer qCancel()
		if _, err := eng.ResumeWaitTicket(qCtx, reg.Ticket.TicketID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded while queued behind B, got %v", err)
		}
		tk2, _, _ := eng.GetWaitTicket(reg.Ticket.TicketID)
		if tk2.ResumeStatus != model.WaitResumePendingJudgment {
			t.Fatalf("queued caller ctx timeout must preserve pending_judgment (not skipped), got %s", tk2.ResumeStatus)
		}

		// Unblock B and drain with a valid context -> ticket resumes ONCE!
		close(blockB)
		if _, err := subB.Wait(context.Background()); err != nil {
			t.Fatalf("subB.Wait: %v", err)
		}
		resList, err := eng.DrainPendingWaitJudgments(context.Background())
		if err != nil || len(resList) != 1 || !resList[0].ExecutedTurn {
			t.Fatalf("expected pending judgment recovered and executed once, got %+v err=%v", resList, err)
		}
		if spec.countContaining("CALLER_CTX_MUST_SURVIVE") != 1 {
			t.Fatalf("expected exactly 1 resume turn, got %d", spec.countContaining("CALLER_CTX_MUST_SURVIVE"))
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("CancelQueuedInProgressResumeNeverResurrectsAfterRestart", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 10, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(true, true)
		concCfg := DefaultConcurrencyConfig()
		concCfg.MaxBackgroundActiveTurns = 1
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, concCfg)

		delA := delegateP303Task(t, eng1, filepath.Join(base, "ws-a"), "task-cancel-inprog-a", "Queued Resume Waiter")
		delB := delegateP303Task(t, eng1, filepath.Join(base, "ws-b"), "task-cancel-inprog-b", "Slot Holder B")

		reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                delA.Task.ID,
			SegmentID:             delA.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "cancel-inprog-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "CANCELLED_QUEUED_RESUME_MUST_NEVER_RUN",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}

		// Occupy single background slot with Task B.
		blockB := make(chan struct{})
		bEntered := spec1.setAction("HOLD_SLOT_B", p303PromptAction{blockCh: blockB})
		subB, err := eng1.SubmitSegmentTurn(context.Background(), SegmentTurnSubmitRequest{
			SegmentID: delB.Segment.SegmentID,
			Prompt:    "HOLD_SLOT_B",
		})
		if err != nil {
			t.Fatalf("SubmitSegmentTurn(B): %v", err)
		}
		<-bEntered

		// Deliver result for A -> A claims in_progress and blocks in ConcurrencyManager queue behind B!
		if _, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			snap := eng1.ConcurrencySnapshot()
			if snap.QueuedCount >= 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// CancelWaitTicket while A's resume is in_progress & queued!
		cResp, err := eng1.CancelWaitTicket(reg.Ticket.TicketID, "master_cancelled_while_queued")
		if err != nil || !cResp.StoppedPendingResume || cResp.Ticket.ResumeStatus != model.WaitResumeSkipped {
			t.Fatalf("expected StoppedPendingResume=true and ResumeStatus=skipped, got %+v err=%v", cResp, err)
		}
		afterCancel, err := eng1.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || afterCancel.ResumeStatus != model.WaitResumeSkipped {
			t.Fatalf("expected ResumeStatus=skipped after goroutine unwound, got %+v err=%v", afterCancel, err)
		}

		close(blockB)
		_, _ = subB.Wait(context.Background())
		if spec1.countContaining("CANCELLED_QUEUED_RESUME_MUST_NEVER_RUN") != 0 {
			t.Fatalf("cancelled queued resume must not run before restart")
		}
		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}

		// Restart Core -> MUST NEVER resurrect!
		spec2 := newP303DriverSpec(true, true)
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, concCfg)
		defer func() { _ = eng2.Close() }()

		afterRestart, _, _ := eng2.GetWaitTicket(reg.Ticket.TicketID)
		if afterRestart.ResumeStatus != model.WaitResumeSkipped {
			t.Fatalf("expected ResumeStatus=skipped preserved across restart, got %s", afterRestart.ResumeStatus)
		}
		if spec2.countContaining("CANCELLED_QUEUED_RESUME_MUST_NEVER_RUN") != 0 {
			t.Fatalf("cancelled queued resume resurrected after restart!")
		}
		assertP303NoSlotLeaks(t, eng2)
	})

	t.Run("PendingResumeAfterPausedSegmentRetriesOnResumeSegment", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 20, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		del := delegateP303Task(t, eng, filepath.Join(base, "ws-paused"), "task-paused-resume", "Paused Segment Waiter")
		segID := del.Segment.SegmentID

		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "paused-seg-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "PAUSED_SEG_EVENTUALLY_RESUMES",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}

		// Pause the segment BEFORE result arrives!
		if _, execErr := eng.PauseSegment(p303OwnerCaller(), model.SegmentControlRequest{
			SegmentID: segID,
			Reason:    "master_paused_temporarily",
		}); execErr != nil {
			t.Fatalf("PauseSegment: %v", execErr)
		}

		if _, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		// Wait for the initial attempt against paused segment to revert cleanly to pending.
		pausedTicket, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || pausedTicket.ResumeStatus != model.WaitResumePending {
			t.Fatalf("expected ResumeStatus=pending while segment paused, got %+v err=%v", pausedTicket, err)
		}

		// Now unpause the segment via ResumeSegment -> wait ticket MUST retry automatically without restart!
		entered := spec.setAction("PAUSED_SEG_EVENTUALLY_RESUMES", p303PromptAction{replyText: "resumed-after-unpause"})
		if _, execErr := eng.ResumeSegment(p303OwnerCaller(), model.SegmentControlRequest{
			SegmentID: segID,
		}); execErr != nil {
			t.Fatalf("ResumeSegment: %v", execErr)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("pending wait ticket failed to retry automatically after ResumeSegment!")
		}
		done, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || done.ResumeStatus != model.WaitResumeCompleted || done.ResumeTurnCount != 1 {
			t.Fatalf("expected completed resume after ResumeSegment, got %+v err=%v", done, err)
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("CrashBetweenCheckpointRotateAndTargetSaveRecoversViaSuccessor", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 30, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(false, false) // no resume/load -> checkpoint_rotate
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())

		del := delegateP303Task(t, eng1, filepath.Join(base, "ws-rotcrash"), "task-rot-crash", "Rotate Crash Waiter")
		segA := del.Segment.SegmentID
		if _, err := eng1.ExecuteSegmentTurn(context.Background(), segA, "ROT_CRASH_INIT"); err != nil {
			t.Fatalf("initial turn: %v", err)
		}

		eng1.SetWaitTicketAutoResume(false)
		reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segA,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "rot-crash-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "ROT_CRASH_RECOVERED_ON_SUCC",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}
		if _, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}

		// Reap segA's process and invoke RestoreOrFallbackSegmentSession directly to
		// seal segA & create rotated successor segN WITHOUT updating ticket.ResumeSegmentID
		// (simulating crash right between checkpoint_rotate and UpdateWaitTicketResumeTargetAtomic)!
		clock.Advance(15 * time.Minute)
		eng1.ReapIdleSegmentSlots(clock.Now())
		rotOutcome, err := eng1.RestoreOrFallbackSegmentSession(context.Background(), segA)
		if err != nil || rotOutcome.Restored || rotOutcome.NewSegmentID == "" || rotOutcome.NewSegmentID == segA {
			t.Fatalf("expected checkpoint_rotate successor, got %+v err=%v", rotOutcome, err)
		}
		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}

		// Restart Core: ticket still points to sealed segA, so startup reconcile MUST
		// follow rotated successor rotOutcome.NewSegmentID and complete ONCE!
		spec2 := newP303DriverSpec(true, true)
		entered := spec2.setAction("ROT_CRASH_RECOVERED_ON_SUCC", p303PromptAction{replyText: "recovered-on-rotated-successor"})
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng2.Close() }()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("failed to recover via rotated successor after crash between checkpoint_rotate and target save")
		}
		done, err := eng2.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || done.ResumeStatus != model.WaitResumeCompleted || done.ResumeSegmentID != rotOutcome.NewSegmentID {
			t.Fatalf("expected completed on rotated successor %s, got %+v err=%v", rotOutcome.NewSegmentID, done, err)
		}
		assertP303NoSlotLeaks(t, eng2)
	})

	t.Run("ExplicitlySealedSegmentSkipsWaitTicketWithoutLooping", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		wsMain := filepath.Join(base, "ws-main")
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 40, 0, 0, time.UTC))

		spec1 := newP303DriverSpec(true, true)
		eng1 := startP303Engine(t, dataDir, wsMain, spec1, clock, DefaultConcurrencyConfig())
		del := delegateP303Task(t, eng1, filepath.Join(base, "ws-sealed"), "task-sealed-wait", "Sealed Segment Waiter")
		segID := del.Segment.SegmentID

		reg, err := eng1.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             segID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "sealed-seg-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "SEALED_SEG_MUST_NEVER_RUN",
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}

		// Explicitly seal the segment (no rotated successor).
		if _, execErr := eng1.SealSegment(p303OwnerCaller(), model.SegmentSealRequest{
			SegmentID: segID,
			Summary:   "explicitly sealed",
			Force:     true,
		}); execErr != nil {
			t.Fatalf("SealSegment: %v", execErr)
		}

		tk, ok, _ := eng1.GetWaitTicket(reg.Ticket.TicketID)
		if !ok || tk.Status != model.WaitTicketStatusCancelled {
			t.Fatalf("expected wait ticket cancelled when owning segment sealed, got ok=%v status=%s", ok, tk.Status)
		}
		late, err := eng1.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		})
		if err != nil || late.Accepted || late.TriggeredWakeup || late.Disposition != model.WaitEvidenceCancelledTicket {
			t.Fatalf("expected cancelled_ticket_ignored on sealed segment ticket, got %+v err=%v", late, err)
		}
		if err := eng1.Close(); err != nil {
			t.Fatalf("eng1.Close: %v", err)
		}

		// Restart -> zero retry loops on ErrSegmentSealed!
		spec2 := newP303DriverSpec(true, true)
		eng2 := startP303Engine(t, dataDir, wsMain, spec2, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng2.Close() }()
		if spec2.countContaining("SEALED_SEG_MUST_NEVER_RUN") != 0 {
			t.Fatalf("explicitly sealed segment ticket must not execute on restart")
		}
		assertP303NoSlotLeaks(t, eng2)
	})

	t.Run("UntargetedV2DeliveryNotSwallowedByV1ArmedTicket", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 19, 50, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		del1 := delegateP303Task(t, eng, filepath.Join(base, "ws-v1"), "task-ver-1", "V1 Waiter")
		del2 := delegateP303Task(t, eng, filepath.Join(base, "ws-v2"), "task-ver-2", "V2 Waiter")

		// T1 armed expecting v1 on TargetRef "build-7".
		reg1, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del1.Task.ID,
			SegmentID:             del1.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "build-7",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "V1_TICKET_RESUME",
		}, nil)
		if err != nil {
			t.Fatalf("reg1: %v", err)
		}

		// Untargeted (TicketID == "") delivery for v2 arrives BEFORE T2 registers!
		// Must buffer as early receipt instead of being swallowed as stale by T1!
		dV2, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TargetKind:    model.WaitTargetExternalCheck,
			TargetRef:     "build-7",
			TargetVersion: "v2",
			Status:        "passed",
		})
		if err != nil || !dV2.BufferedEarly || dV2.Disposition != model.WaitEvidenceEarlyBuffered {
			t.Fatalf("expected untargeted v2 delivery buffered as early receipt, got %+v err=%v", dV2, err)
		}

		// T2 registers expecting v2 -> pairs atomically and resumes ONCE; T1 stays armed!
		reg2, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del2.Task.ID,
			SegmentID:             del2.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "build-7",
			ExpectedTargetVersion: "v2",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
			ResumePromptTemplate:  "V2_TICKET_RESUME",
		}, nil)
		if err != nil || !reg2.PairedEarlyReceipt || !reg2.TriggeredWakeup {
			t.Fatalf("expected T2 to pair with buffered v2 early receipt, got %+v err=%v", reg2, err)
		}
		done2, err := eng.AwaitWaitTicketResume(context.Background(), reg2.Ticket.TicketID)
		if err != nil || done2.ResumeStatus != model.WaitResumeCompleted || done2.ResumeTurnCount != 1 {
			t.Fatalf("expected T2 completed once, got %+v err=%v", done2, err)
		}
		t1State, _, _ := eng.GetWaitTicket(reg1.Ticket.TicketID)
		if t1State.Status != model.WaitTicketStatusArmed {
			t.Fatalf("expected T1 to remain armed, got %s", t1State.Status)
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("CancelFulfilledPendingJudgmentClearsTaskAndSegmentWaitingReason", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		del := delegateP303Task(t, eng, filepath.Join(base, "ws-clear"), "task-clear-pj", "Clear Pending Judgment")
		reg, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             del.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "clear-pj-target",
			ExpectedTargetVersion: "v1",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
		}, nil)
		if err != nil {
			t.Fatalf("reg: %v", err)
		}

		eng.SetWaitResumeModelAvailable(false)
		if _, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
			TicketID:      reg.Ticket.TicketID,
			TargetVersion: "v1",
			Status:        "passed",
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		parked, err := eng.AwaitWaitTicketResume(context.Background(), reg.Ticket.TicketID)
		if err != nil || parked.ResumeStatus != model.WaitResumePendingJudgment {
			t.Fatalf("expected pending_judgment, got %+v err=%v", parked, err)
		}

		cResp, err := eng.CancelWaitTicket(reg.Ticket.TicketID, "no_longer_needed")
		if err != nil || !cResp.StoppedPendingResume || cResp.Ticket.ResumeStatus != model.WaitResumeSkipped {
			t.Fatalf("expected StoppedPendingResume=true, got %+v err=%v", cResp, err)
		}
		taskAfter, _, _ := eng.store.GetTask(del.Task.ID)
		if taskAfter.Status != "in_progress" || taskAfter.WaitingReason != "" {
			t.Fatalf("expected task unblocked with empty WaitingReason, got status=%q reason=%q", taskAfter.Status, taskAfter.WaitingReason)
		}
		segAfter, _, _ := eng.store.GetSegmentNode(del.Segment.SegmentID)
		if segAfter.WaitingReason != "" {
			t.Fatalf("expected segment WaitingReason cleared, got %q", segAfter.WaitingReason)
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("PendingArmEarlyDuplicateCountedOnce", func(t *testing.T) {
		base := t.TempDir()
		clock := newP303Clock(time.Date(2026, 12, 20, 20, 10, 0, 0, time.UTC))
		spec := newP303DriverSpec(true, true)
		eng := startP303Engine(t, filepath.Join(base, "data"), filepath.Join(base, "ws-main"), spec, clock, DefaultConcurrencyConfig())
		defer func() { _ = eng.Close() }()

		del := delegateP303Task(t, eng, filepath.Join(base, "ws-dup1"), "task-dup-once", "Dup Once Waiter")
		prep, err := eng.PrepareWaitTicket(model.WaitTicketRegisterRequest{
			TaskID:                del.Task.ID,
			SegmentID:             del.Segment.SegmentID,
			TargetKind:            model.WaitTargetExternalCheck,
			TargetRef:             "dup-once-target",
			ExpectedTargetVersion: "v2",
			DeadlineAt:            clock.Now().Add(30 * time.Minute),
		})
		if err != nil {
			t.Fatalf("PrepareWaitTicket: %v", err)
		}

		for i := 0; i < 2; i++ {
			if _, err := eng.DeliverWaitResult(context.Background(), model.WaitResultDelivery{
				ReceiptID:     fmt.Sprintf("dup-once-rcpt-%d", i),
				TicketID:      prep.TicketID,
				TargetVersion: "v2",
				Status:        "passed",
				Summary:       "same content",
			}); err != nil {
				t.Fatalf("deliver #%d: %v", i, err)
			}
		}

		if _, err := eng.RegisterAndYieldWait(context.Background(), model.WaitTicketRegisterRequest{
			TicketID:  prep.TicketID,
			SegmentID: del.Segment.SegmentID,
		}, nil); err != nil {
			t.Fatalf("RegisterAndYieldWait: %v", err)
		}
		done, err := eng.AwaitWaitTicketResume(context.Background(), prep.TicketID)
		if err != nil {
			t.Fatalf("AwaitWaitTicketResume: %v", err)
		}
		if done.DuplicateDeliveries != 1 {
			t.Fatalf("expected DuplicateDeliveries == 1 (no double-counting), got %d", done.DuplicateDeliveries)
		}
		dupEvidence := 0
		for _, ev := range done.Evidence {
			if ev.Disposition == model.WaitEvidenceDuplicate {
				dupEvidence++
			}
		}
		if dupEvidence != 1 {
			t.Fatalf("expected exactly 1 duplicate evidence record, got %d (%+v)", dupEvidence, done.Evidence)
		}
		assertP303NoSlotLeaks(t, eng)
	})

	t.Run("CanonicalWaitTargetKeyIsInjective", func(t *testing.T) {
		k1 := model.CanonicalWaitTargetKey(model.WaitTargetExternalCheck, "repo:dorothy", "")
		k2 := model.CanonicalWaitTargetKey(model.WaitTargetKind("external_check:repo"), "dorothy", "")
		k3 := model.CanonicalWaitTargetKey("", "", "external_check:repo:dorothy")
		if k1 == k2 || k1 == k3 || k2 == k3 {
			t.Fatalf("expected 3 distinct canonical keys, got k1=%q k2=%q k3=%q", k1, k2, k3)
		}
		// Verify idempotency when passing already-canonicalized key back as explicitKey.
		if got := model.CanonicalWaitTargetKey(model.WaitTargetExternalCheck, "repo:dorothy", k1); got != k1 {
			t.Fatalf("expected idempotent canonical key %q, got %q", k1, got)
		}
		if got := model.CanonicalWaitTargetKey("", "", k3); got != k3 {
			t.Fatalf("expected idempotent explicit canonical key %q, got %q", k3, got)
		}
	})
}
