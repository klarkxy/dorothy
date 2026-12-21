// Package core implements Dorothy's orchestration engine: the persistent serial
// main queue, hidden continuous ACP session and D40 rotation state machine,
// proactive reminder scheduler, isolated background dream runner, idle process
// reaper, local 127.0.0.1 HTTP IPC server for doro, and UI Command/Event bus.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/browser"
	"dorothy/internal/capability"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

const (
	defaultSchedulerInterval        = time.Second
	defaultSnapshotMessages         = 200
	defaultSnapshotReminderTriggers = 200
	defaultSubscriberBuffer         = 64
	defaultRecentTurns              = 4
)

var (
	// ErrEngineNotStarted is returned when operations require a running Engine.
	ErrEngineNotStarted = errors.New("core: engine is not started")
	// ErrEngineClosed is returned when operations are invoked after Close.
	ErrEngineClosed = errors.New("core: engine is closed")
	// ErrDriverUnavailable indicates no ACP driver could be started for an inference turn (V2-36).
	ErrDriverUnavailable = errors.New("core: acp driver unavailable")
	// ErrStaleTurnEpoch indicates a turn or dream completed after a newer driver/harness switch (V2-37).
	ErrStaleTurnEpoch = errors.New("core: stale driver epoch")
	// ErrMessageNotWithdrawable is returned when trying to withdraw a message that was already delivered.
	ErrMessageNotWithdrawable = errors.New("core: message already delivered and cannot be withdrawn")
	errStaleBeforeDispatch    = errors.New("core: stale driver epoch before dispatch")
	errQueueItemCancelled     = errors.New("core: queue item cancelled")
	errBackgroundSlotDeferred = errors.New("core: background slot saturated")
)

// EngineOptions configures a Dorothy Core Engine instance.
type EngineOptions struct {
	Config                   model.AppConfig
	ConfigPath               string
	DoroBinDir               string
	NewACPClient             func() acpclient.SessionRunner
	Browser                  browser.BrowserController
	SchedulerInterval        time.Duration
	EventBufferSize          int
	Now                      func() time.Time
	DiscoverAgents           func([]model.CustomAgentConfig) []model.DiscoveredAgent
	ProbeAgent               func(context.Context, acpclient.StartOptions) (acpclient.ProbeResult, error)
	ReminderExternalNotifier func(context.Context, model.ReminderTrigger) (string, error)
	TaskListSource           TaskListSource
	ReflexWriteVerifier      ReflexWriteVerifier
	ReflexAfterMutateHook    ReflexDispatchHook
	ExternalTaskClient       ExternalTaskClient
	ExternalWriteVerifier    ExternalWriteVerifier
	DotTakeoverJudge         DotTakeoverJudge
	TakeoverEnvInspector     TakeoverEnvInspector
}

// Engine is the central orchestration runtime for Dorothy Phase 1.
// It satisfies the UI layer's CoreBridge boundary (Send, Subscribe, Snapshot).
type Engine struct {
	standalone               bool
	ownerToken               string
	auth                     *AuthRegistry
	doroBinDir               string
	newACPClient             func() acpclient.SessionRunner
	browser                  browser.BrowserController
	caps                     *capability.Manager
	schedulerInterval        time.Duration
	nowFn                    func() time.Time
	discoverAgents           func([]model.CustomAgentConfig) []model.DiscoveredAgent
	probeAgent               func(context.Context, acpclient.StartOptions) (acpclient.ProbeResult, error)
	reminderExternalNotifier func(context.Context, model.ReminderTrigger) (string, error)

	cfgMu      sync.RWMutex
	cfg        model.AppConfig
	configPath string

	policyMu        sync.RWMutex
	configWriteMu   sync.Mutex
	configVersion   int64
	configRevisions []model.ConfigRevision
	harnessAvail    map[string]harnessAvailState

	agentsMu sync.RWMutex
	agents   []model.DiscoveredAgent
	probing  map[string]bool

	lifeMu      sync.Mutex
	started     bool
	closed      bool
	instanceID  string
	runCtx      context.Context
	runCancel   context.CancelFunc
	wg          sync.WaitGroup
	store       *storage.Store
	history     *storage.HistoryLog
	segDocs     *storage.SegmentDocStore
	ipcServer   *http.Server
	ipcListener net.Listener
	ipcPath     string

	ipcInfoMu sync.RWMutex
	ipcInfo   model.IPCInfo

	// schedMu serializes reminder reconciliation and due-reminder ticks so
	// startup recovery and periodic ticks never race on history verification.
	schedMu sync.Mutex

	// segMu serializes read-modify-write updates to SegmentState so concurrent
	// NeedsRotation flags from UI edits or dream passes are never clobbered.
	segMu sync.Mutex

	// slotsMu protects per-segment isolated runtime slots so pausing, cancelling,
	// or running turns on one segment never blocks other active segments or Core (V2-60).
	slotsMu sync.RWMutex
	slots   map[string]*segmentSlot

	// concurrency coordinates P3-02 active inference slots, reserved foreground
	// capacity, per-harness concurrency caps, and idle process residency (D146, V3-02).
	concurrency *ConcurrencyManager

	// waitTickets coordinates P3-03 durable wait tickets, slot yielding, and
	// exactly-once ticket resumption (Issue #28, V3-03, D146).
	waitTickets *WaitTicketManager

	// acpMu serializes main-session ACP lifecycle and prompt execution.
	acpMu          sync.Mutex
	acpClient      acpclient.SessionRunner
	acpClientEpoch uint64

	// driverEpoch increments monotonically on every harness/workspace switch so
	// stale late callbacks from an old driver can never overwrite new state (V2-37).
	driverEpoch    atomic.Uint64
	mergeIntentSeq atomic.Uint64
	turnTokenSeq   atomic.Uint64

	// turnMu stores fast-read status and cancellation hooks for the active turn
	// without contending with long-running ACP prompts held under acpMu.
	turnMu          sync.RWMutex
	busy            bool
	agentStarting   bool
	turnPhase       model.TurnPhase
	activeClient    acpclient.SessionRunner
	activeSessionID string
	activeMsgID     string
	activeTurnEpoch uint64
	activeTurnToken uint64
	turnCancel      context.CancelFunc
	lastError       string

	// sendDedupMu serializes CmdSendMessage deduplication when Command.ID is supplied.
	sendDedupMu sync.Mutex

	// dreamMu serializes background dream passes; dreamQueued deduplicates
	// periodic scheduler enqueues.
	dreamMu       sync.Mutex
	dreamQueued   atomic.Bool
	dreamCancelMu sync.Mutex
	dreamCancel   context.CancelFunc

	wakeQueue chan struct{}
	wakeTurn  chan struct{}

	taskMu          sync.RWMutex
	tasks           map[string]model.ManagedTask
	taskListSource  TaskListSource
	msgWorkspaces   map[string]string
	dreamCandidates []map[string]any

	p210Mu               sync.RWMutex
	extTaskClient        ExternalTaskClient
	extWriteVerifier     ExternalWriteVerifier
	takeoverJudge        DotTakeoverJudge
	takeoverEnvInspector TakeoverEnvInspector

	idempMu  sync.Mutex
	inFlight map[string]*inFlightRequest

	clientsMu     sync.RWMutex
	nextClientID  uint64
	clients       map[string]*model.ClientSession
	clientStreams map[string]int

	reflexMu              sync.Mutex
	reflexRuleSchedMu     sync.Mutex
	reviewPending         atomic.Bool
	reviewActive          atomic.Bool
	watchingPRs           atomic.Bool
	reflexRunSeq          atomic.Uint64
	reflexReqLocks        map[string]*reflexRequestLock
	reflexWriteVerifier   ReflexWriteVerifier
	reflexAfterMutateHook ReflexDispatchHook
	reflexActionObserver  ReflexActionObserver
	gv06                  *gv06Manager

	subMu       sync.RWMutex
	subsClosed  bool
	nextSubID   uint64
	subscribers map[uint64]*eventSubscriber
	eventSeq    uint64
	eventLog    []model.Event
	eventLogCap int
}

// NewEngine constructs an unstarted Engine with validated options and defaults.
func NewEngine(opts EngineOptions) (*Engine, error) {
	cfg := opts.Config
	cfgPath := strings.TrimSpace(opts.ConfigPath)

	if strings.TrimSpace(cfg.DataDir) == "" {
		if cfgPath != "" {
			cfg.DataDir = filepath.Dir(cfgPath)
		} else {
			return nil, errors.New("core: Config.DataDir is required")
		}
	}
	cfg.DataDir = filepath.Clean(cfg.DataDir)
	if abs, err := filepath.Abs(cfg.DataDir); err == nil {
		cfg.DataDir = abs
	}

	if strings.TrimSpace(cfg.WorkspaceDir) == "" {
		cfg.WorkspaceDir = filepath.Join(cfg.DataDir, "workspace")
	} else {
		cfg.WorkspaceDir = filepath.Clean(cfg.WorkspaceDir)
		if abs, err := filepath.Abs(cfg.WorkspaceDir); err == nil {
			cfg.WorkspaceDir = abs
		}
	}

	if cfg.Harness.Kind == "" {
		cfg.Harness.Kind = model.HarnessClaude
	}
	if strings.TrimSpace(cfg.Theme) == "" {
		cfg.Theme = "system"
	}
	cfg.Address = model.NormalizeAddress(cfg.Address)
	cfg.FontSize = model.ClampFontSize(cfg.FontSize)
	cfg.FontFamily = strings.TrimSpace(cfg.FontFamily)

	if cfgPath == "" {
		cfgPath = filepath.Join(cfg.DataDir, "config.json")
	} else {
		cfgPath = filepath.Clean(cfgPath)
	}

	newClient := opts.NewACPClient
	if newClient == nil {
		newClient = func() acpclient.SessionRunner {
			return acpclient.NewClient()
		}
	}

	br := opts.Browser
	if br == nil {
		br = browser.NewManager(browser.ManagerOptions{
			DataDir:      cfg.DataDir,
			Config:       cfg.Browser,
			WrapExternal: persona.WrapExternalContent,
		})
	}

	schedInterval := opts.SchedulerInterval
	if schedInterval <= 0 {
		schedInterval = defaultSchedulerInterval
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	discoverFn := opts.DiscoverAgents
	if discoverFn == nil {
		agentsDir := cfg.AgentsDir()
		discoverFn = func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			agents, _ := acpclient.DiscoverAgentsInDir(agentsDir, custom)
			return agents
		}
	}
	probeFn := opts.ProbeAgent
	if probeFn == nil {
		probeFn = acpclient.ProbeAgent
	}

	eventBufCap := opts.EventBufferSize
	if eventBufCap <= 0 {
		eventBufCap = defaultEventBufferSize
	}

	eng := &Engine{
		doroBinDir:               strings.TrimSpace(opts.DoroBinDir),
		newACPClient:             newClient,
		browser:                  br,
		schedulerInterval:        schedInterval,
		nowFn:                    nowFn,
		discoverAgents:           discoverFn,
		probeAgent:               probeFn,
		reminderExternalNotifier: opts.ReminderExternalNotifier,
		cfg:                      cloneAppConfig(cfg),
		configPath:               cfgPath,
		auth:                     newAuthRegistry(false, ""),
		turnPhase:                model.TurnPhaseIdle,
		probing:                  make(map[string]bool),
		tasks:                    make(map[string]model.ManagedTask),
		taskListSource:           opts.TaskListSource,
		msgWorkspaces:            make(map[string]string),
		inFlight:                 make(map[string]*inFlightRequest),
		clients:                  make(map[string]*model.ClientSession),
		clientStreams:            make(map[string]int),
		slots:                    make(map[string]*segmentSlot),
		concurrency:              newConcurrencyManager(DefaultConcurrencyConfig(), nowFn),
		waitTickets:              newWaitTicketManager(),
		reflexReqLocks:           make(map[string]*reflexRequestLock),
		reflexWriteVerifier:      opts.ReflexWriteVerifier,
		reflexAfterMutateHook:    opts.ReflexAfterMutateHook,
		extTaskClient:            opts.ExternalTaskClient,
		extWriteVerifier:         opts.ExternalWriteVerifier,
		takeoverJudge:            opts.DotTakeoverJudge,
		takeoverEnvInspector:     opts.TakeoverEnvInspector,
		wakeQueue:                make(chan struct{}, 1),
		wakeTurn:                 make(chan struct{}, 1),
		subscribers:              make(map[uint64]*eventSubscriber),
		eventLogCap:              eventBufCap,
	}
	eng.driverEpoch.Store(1)
	eng.concurrency.SetOnSlotFreed(eng.signalTurn)
	return eng, nil
}

// Start opens persistence, syncs workspace persona files, recovers stranded
// queue work, starts the local HTTP IPC server, and launches background loops.
func (e *Engine) Start(ctx context.Context) error {
	return e.startLifeLoop(ctx, nil)
}

// startLifeLoop starts Dorothy's Life Loop in both desktop and standalone modes.
// It takes ownership of the pre-opened store when called by StartLocal.
func (e *Engine) startLifeLoop(ctx context.Context, store *storage.Store) error {
	e.lifeMu.Lock()

	if e.closed {
		e.lifeMu.Unlock()
		return ErrEngineClosed
	}
	if e.started {
		e.lifeMu.Unlock()
		return nil
	}

	cfg := e.getConfig()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		e.lifeMu.Unlock()
		return fmt.Errorf("core: create data dir %q: %w", cfg.DataDir, err)
	}

	if store == nil {
		var err error
		store, err = storage.Open(filepath.Join(cfg.DataDir, "dorothy.db"))
		if err != nil {
			e.lifeMu.Unlock()
			return fmt.Errorf("core: open store: %w", err)
		}
	}
	store.SetNowFunc(e.nowFn)

	history, err := storage.NewHistoryLogWithNow(filepath.Join(cfg.DataDir, "history"), e.nowFn)
	if err != nil {
		_ = store.Close()
		e.lifeMu.Unlock()
		return fmt.Errorf("core: open history log: %w", err)
	}

	if err := persona.SyncWorkspaceFilesWithOptions(cfg.WorkspaceDir, persona.WorkspaceOptions{
		Address:      cfg.Address,
		Persona:      cfg.Persona,
		EnableDeepUI: cfg.EnableDeepUI,
	}); err != nil {
		_ = store.Close()
		e.lifeMu.Unlock()
		return fmt.Errorf("core: sync workspace files: %w", err)
	}

	if _, err := store.RecoverProcessingWithEvidence(func(item model.QueueItem) (bool, string) {
		if item.Kind != model.QueueMasterMessage || strings.TrimSpace(item.RefID) == "" || history == nil {
			return false, ""
		}
		msgs, err := history.Since(item.RefID, 1000)
		if err != nil {
			return false, ""
		}
		// Pass 1: exact explicit ReplyToMsgID correlation (immune to interleaved
		// back-to-back master messages like M1 -> M2 -> D1(reply_to=M1)).
		for _, m := range msgs {
			if m.Speaker == model.SpeakerDot && m.ReplyToMsgID == item.RefID {
				return true, m.ID
			}
		}
		// Pass 2: legacy fallback only for Dot messages written without ReplyToMsgID
		// that immediately follow item.RefID before any subsequent master message.
		for _, m := range msgs {
			if m.Speaker == model.SpeakerMaster && m.ID != item.RefID {
				break
			}
			if m.Speaker == model.SpeakerDot && m.ReplyToMsgID == "" {
				return true, m.ID
			}
		}
		return false, ""
	}); err != nil {
		_ = store.Close()
		e.lifeMu.Unlock()
		return fmt.Errorf("core: recover processing queue items: %w", err)
	}
	seg, segErr := store.GetSegmentState()
	if segErr == nil {
		if seg.DriverEpoch > e.driverEpoch.Load() {
			e.driverEpoch.Store(seg.DriverEpoch)
		}
		if seg.TurnPhase != "" && seg.TurnPhase != model.TurnPhaseIdle {
			seg.TurnPhase = model.TurnPhaseIdle
			_ = store.SaveSegmentState(seg)
		}
	}
	if !e.standalone {
		_, _ = store.ResumeWaitingQueueItems()
	}
	if _, _, dagErr := store.EnsureMainSegmentGraph(cfg.Harness.Kind, cfg.Harness.Model, cfg.WorkspaceDir, history.Segments()); dagErr != nil {
		_ = store.Close()
		e.lifeMu.Unlock()
		return fmt.Errorf("core: ensure main segment graph: %w", dagErr)
	}
	if persistedTasks, tErr := store.ListTasks(""); tErr == nil {
		e.taskMu.Lock()
		for _, t := range persistedTasks {
			e.tasks[t.ID] = t
		}
		e.taskMu.Unlock()
	}

	instTok, tokErr := generateHexToken(8)
	if tokErr != nil {
		_ = store.Close()
		e.lifeMu.Unlock()
		return fmt.Errorf("core: generate instance id: %w", tokErr)
	}

	e.instanceID = "inst-" + instTok
	e.store = store
	e.history = history
	e.segDocs = history.Segments()
	e.auth = newAuthRegistry(e.standalone, e.ownerToken)
	_, _ = e.ReconcileSegmentTopologyOnStartup()
	e.initCapabilitiesLocked()

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, runCancel := context.WithCancel(baseCtx)
	e.runCtx = runCtx
	e.runCancel = runCancel
	if err := e.startIPCLocked(cfg.DataDir); err != nil {
		runCancel()
		_ = store.Close()
		e.store = nil
		e.history = nil
		e.lifeMu.Unlock()
		return err
	}
	if err := e.store.RecoverReviewAnalyses(); err != nil {
		e.lifeMu.Unlock()
		_ = e.Close()
		return fmt.Errorf("recover review analyses: %w", err)
	}
	e.reviewPending.Store(true)
	e.started = true

	if !e.standalone {
		e.wg.Add(2)
		go func() {
			defer e.wg.Done()
			e.queueLoop(runCtx)
		}()
		go func() {
			defer e.wg.Done()
			e.turnWorkerLoop(runCtx)
		}()
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.schedulerLoop(runCtx)
	}()

	e.lifeMu.Unlock()

	e.initConfigRevisions()

	// Immediately reconcile interrupted reminder triggers, persistent reflex rules,
	// and P3-03 durable wait tickets across restarts (V2-35, V2-77, V3-03).
	e.checkDueReminders(runCtx, e.now())
	e.checkDueReflexRules(runCtx, e.now())
	_, _ = e.ReconcileWaitTicketsOnStartup(runCtx)
	if !e.standalone {
		// Discover ACP and wake both control and turn queues only in desktop/runtime mode.
		e.emitAgentsUpdated(e.refreshAgents())
		e.signalAllQueues()
	}
	e.emitStatusChanged()
	return nil
}

// Close gracefully cancels background loops, shuts down the HTTP IPC server,
// removes ipc.json, closes the ACP runner and managed browser, and closes bbolt.
func (e *Engine) Close() error {
	e.lifeMu.Lock()
	if e.closed {
		e.lifeMu.Unlock()
		return nil
	}
	e.closed = true
	wasStarted := e.started
	runCancel := e.runCancel
	ipcServer := e.ipcServer
	ipcPath := e.ipcPath
	store := e.store
	e.lifeMu.Unlock()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if e.auth != nil {
		e.auth.SealAll()
	}
	if runCancel != nil {
		runCancel()
	}
	if e.waitTickets != nil {
		e.waitTickets.Close()
	}
	if e.concurrency != nil {
		e.concurrency.Close()
	}
	e.cancelCurrentTurn()

	if ipcServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := ipcServer.Shutdown(shutdownCtx)
		cancel()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = ipcServer.Close()
			recordErr(err)
		}
	}
	if ipcPath != "" {
		if err := removeDiscoveryFile(ipcPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			recordErr(err)
		}
	}

	if wasStarted {
		e.wg.Wait()
	}
	if e.waitTickets != nil {
		e.waitTickets.Wait()
	}

	e.acpMu.Lock()
	recordErr(e.closeACPClientLocked())
	e.acpMu.Unlock()
	recordErr(e.closeAllSegmentSlots())

	if e.browser != nil {
		recordErr(e.browser.Close())
	}
	if e.caps != nil {
		recordErr(e.caps.Close())
	}

	if store != nil {
		recordErr(store.Close())
	}

	e.closeSubscribers()
	return firstErr
}

// removeDiscoveryFile removes ipc.json during shutdown, retrying briefly on Windows
// where a concurrent local client (e.g., RemoteBridge polling ipc.json) may transiently
// hold a read handle causing a sharing violation.
func removeDiscoveryFile(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) || runtime.GOOS != "windows" {
		return err
	}
	for range 15 {
		time.Sleep(15 * time.Millisecond)
		err = os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return err
}

// Auth returns Core's runtime capability registry for issuing/revoking scoped tokens.
func (e *Engine) Auth() *AuthRegistry {
	return e.auth
}

// IPCInfo returns the active HTTP IPC connection info (address, bearer token, PID).
func (e *Engine) IPCInfo() model.IPCInfo {
	e.ipcInfoMu.RLock()
	defer e.ipcInfoMu.RUnlock()
	return e.ipcInfo
}

// Subscribe registers a non-blocking buffered event listener for UI updates.
func (e *Engine) Subscribe() (<-chan model.Event, func()) {
	ch := make(chan model.Event, defaultSubscriberBuffer)

	e.subMu.Lock()
	if e.subsClosed {
		e.subMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	e.nextSubID++
	id := e.nextSubID
	e.subscribers[id] = &eventSubscriber{
		id:         id,
		ch:         ch,
		notifiable: true,
	}
	e.subMu.Unlock()

	return ch, e.makeUnsubFunc(id)
}

// Snapshot builds a full serializable view of Dorothy's state for UI hydration.
func (e *Engine) Snapshot() model.StateSnapshot {
	instID := e.InstanceID()
	lastSeq := e.LastEventSeq()
	snap := model.StateSnapshot{
		InstanceID:           instID,
		LastEventSeq:         lastSeq,
		Status:               e.runtimeStatus(),
		Config:               model.SanitizeAppConfig(e.getConfig()),
		Agents:               e.listAgents(),
		Messages:             []model.HistoryMessage{},
		Agreements:           []model.Agreement{},
		Cognitions:           []model.Cognition{},
		Reminders:            []model.Reminder{},
		ReminderTriggers:     []model.ReminderTrigger{},
		Branches:             []model.BranchRefState{},
		Workspaces:           []model.Workspace{},
		Tasks:                []model.ManagedTask{},
		PendingNotifications: []model.PendingNotification{},
	}

	if e.history != nil {
		if msgs, err := e.history.Recent(defaultSnapshotMessages); err == nil && msgs != nil {
			withdrawn := e.withdrawnRefIDs()
			if len(withdrawn) > 0 {
				filtered := make([]model.HistoryMessage, 0, len(msgs))
				for _, m := range msgs {
					if _, isWithdrawn := withdrawn[m.ID]; isWithdrawn {
						continue
					}
					filtered = append(filtered, m)
				}
				snap.Messages = filtered
			} else {
				snap.Messages = msgs
			}
		}
	}
	if e.store != nil {
		if ags, err := e.store.ListAgreements(false); err == nil && ags != nil {
			snap.Agreements = ags
		}
		if cogs, err := e.store.ListCognitions(false); err == nil && cogs != nil {
			snap.Cognitions = cogs
		}
		if rems, err := e.store.ListReminders(true); err == nil && rems != nil {
			snap.Reminders = rems
		}
		if trigs, err := e.store.ListRecentReminderTriggers("", false, defaultSnapshotReminderTriggers); err == nil && trigs != nil {
			snap.ReminderTriggers = trigs
		}
		if dream, err := e.store.GetDreamState(); err == nil {
			snap.Dream = dream
		}
		if seg, err := e.store.GetSegmentState(); err == nil {
			snap.Segment = seg
		}
		if branches, err := e.store.ListBranches(); err == nil && branches != nil {
			snap.Branches = branches
		}
		if workspaces, err := e.store.ListWorkspaces(); err == nil && workspaces != nil {
			snap.Workspaces = workspaces
		}
		if tasks, err := e.store.ListTasks(""); err == nil && tasks != nil {
			snap.Tasks = tasks
		}
		if notifs, err := e.store.ListPendingNotifications(true); err == nil && notifs != nil {
			snap.PendingNotifications = notifs
		}
	}
	return snap
}

// Send handles a UI -> Core serializable Command (architecture.md §9.1).
// When ClientID and RequestID (or ID) are provided on a mutating command, Core
// deduplicates reconnect retries via the durable request ledger (V2-47).
func (e *Engine) Send(cmd model.Command) error {
	if err := e.ensureRunning(); err != nil {
		return err
	}
	reqID := strings.TrimSpace(cmd.RequestID)
	if reqID == "" {
		reqID = strings.TrimSpace(cmd.ID)
	}
	if cmd.Kind == model.CmdSendMessage && cmd.RequestID != "" && cmd.ClientID == "" {
		cmd.ClientID = "embedded"
	}
	if strings.TrimSpace(cmd.ClientID) != "" && reqID != "" && cmd.Kind != model.CmdRequestSnapshot {
		rawCmd, _ := json.Marshal(cmd)
		_, _, _, execErr := e.executeIdempotent(
			model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"},
			cmd.ClientID,
			reqID,
			"command:"+string(cmd.Kind),
			cmd.TargetID,
			cmd.WorkspaceID,
			cmd.ExpectedVersion,
			rawCmd,
			func() (any, int, *ActionExecError) {
				if err := e.sendDirect(cmd); err != nil {
					return nil, http.StatusBadRequest, &ActionExecError{
						Status:  http.StatusBadRequest,
						Code:    "command_failed",
						Message: err.Error(),
					}
				}
				return map[string]any{"status": "accepted"}, http.StatusAccepted, nil
			},
		)
		if execErr != nil {
			return execErr
		}
		return nil
	}
	return e.sendDirect(cmd)
}

func (e *Engine) sendDirect(cmd model.Command) error {
	return e.sendDirectWithCaller(model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}, cmd)
}

func (e *Engine) sendDirectWithCaller(caller model.CallerIdentity, cmd model.Command) error {
	switch cmd.Kind {
	case model.CmdSendMessage:
		cmd.Text = model.NormalizeMessageLines(cmd.Text)
		if !cmd.OwnerSpan.ValidFor(cmd.Text) {
			return errors.New("core: invalid owner text range")
		}
		text := strings.TrimSpace(cmd.Text)
		if text == "" {
			return errors.New("core: message text must not be empty")
		}
		cmdID := strings.TrimSpace(cmd.ID)
		if cmdID != "" {
			e.sendDedupMu.Lock()
			defer e.sendDedupMu.Unlock()
			if existingMsgID, ok, err := e.store.GetCommandDedup(cmdID); err == nil && ok && existingMsgID != "" {
				return nil
			}
		}
		branchRef := strings.TrimSpace(cmd.BranchRef)
		if branchRef == "" {
			branchRef = "main"
		}
		seg, _ := e.store.GetSegmentState()
		segID := seg.SegmentID
		if br, ok, err := e.store.GetBranch(branchRef); err == nil && ok && br.HeadSegmentID != "" {
			segID = br.HeadSegmentID
		}
		// P3-02 (D146, D163): When master sends a new UI message on main while the
		// current foreground head S1 is actively constructing (running tools), smoothly
		// demote S1 to a background slot and advance HEAD(main) to fresh foreground S2
		// so the interrupting message runs immediately with zero waiting.
		if !e.standalone && branchRef == "main" && segID != "" && e.getSegmentTurnPhase(segID) == model.TurnPhaseConstructing {
			if newFGID, okPreempt := e.tryPreemptMainForegroundForMaster(segID, cmd.Text); okPreempt && newFGID != "" {
				segID = newFGID
			}
		}
		msg, err := e.history.AppendMessage(model.HistoryMessage{Speaker: model.SpeakerMaster, Text: cmd.Text, SegmentID: segID, OwnerSpan: cmd.OwnerSpan})
		if err != nil {
			return fmt.Errorf("core: append master message: %w", err)
		}
		changed, err := e.enqueueMasterMessage(msg, persona.MessageForReasoning(msg), cmdID, branchRef)
		if err != nil {
			return fmt.Errorf("core: enqueue master message: %w", err)
		}
		if ws := strings.TrimSpace(cmd.WorkspaceID); ws != "" {
			e.TagMessageWorkspace(msg.ID, ws)
		}
		e.broadcast(model.Event{
			Kind:        model.EventMessageAdded,
			Timestamp:   e.now().UTC(),
			BranchRef:   branchRef,
			SegmentID:   segID,
			WorkspaceID: strings.TrimSpace(cmd.WorkspaceID),
			Message:     &msg,
		})
		for _, rem := range changed {
			e.emitReminderChanged(&rem)
		}
		e.signalTurn()
		e.emitStatusChanged()
		return nil

	case model.CmdWithdrawMessage:
		return e.WithdrawPendingMessage(cmd.TargetID)

	case model.CmdCancelTurn:
		e.cancelCurrentTurn()
		return nil

	case model.CmdRequestSnapshot:
		snap := e.Snapshot()
		e.broadcast(model.Event{
			Kind:      model.EventSnapshot,
			Timestamp: e.now().UTC(),
			Snapshot:  &snap,
		})
		return nil

	case model.CmdUpdateConfig:
		if cmd.Config == nil {
			return errors.New("core: config is required")
		}
		e.configWriteMu.Lock()
		defer e.configWriteMu.Unlock()
		oldCfg := e.getConfig()
		nextHarness := cmd.Config.Harness.Kind
		if nextHarness == "" {
			nextHarness = model.HarnessClaude
		}
		if nextHarness != oldCfg.Harness.Kind || strings.TrimSpace(cmd.Config.Harness.Model) != strings.TrimSpace(oldCfg.Harness.Model) {
			dec := e.EvaluateModelInvocation(string(nextHarness), cmd.Config.Harness.Model, model.CallPurposeMainChat, nil, "", "", nil)
			if !dec.Allowed {
				return fmt.Errorf("%w: %s", ErrModelPolicyBlocked, dec.Reason)
			}
		}
		return e.applyConfigUpdate(*cmd.Config, "config_updated")

	case model.CmdSwitchHarness:
		if cmd.Harness == nil {
			return errors.New("core: harness config is required")
		}
		e.configWriteMu.Lock()
		defer e.configWriteMu.Unlock()
		dec := e.EvaluateModelInvocation(string(cmd.Harness.Kind), cmd.Harness.Model, model.CallPurposeMainChat, nil, "", "", nil)
		if !dec.Allowed {
			return fmt.Errorf("%w: %s", ErrModelPolicyBlocked, dec.Reason)
		}
		updated := e.getConfig()
		updated.Harness = cloneHarnessConfig(*cmd.Harness)
		return e.applyConfigUpdate(updated, "harness_switched")

	case model.CmdRotateSegment:
		reason := strings.TrimSpace(cmd.Reason)
		if reason == "" {
			reason = "manual_rotate"
		}
		if _, err := e.markNeedsRotation(reason); err != nil {
			return err
		}
		if err := e.enqueueRotateSegment(reason, true); err != nil {
			return err
		}
		e.emitStatusChanged()
		return nil

	case model.CmdTriggerDream:
		if err := e.enqueueDreamTick(true); err != nil {
			return err
		}
		e.emitStatusChanged()
		return nil

	case model.CmdRemoveAgreement:
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionAgreementRemove, TargetID: cmd.TargetID,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdUpdateAgreement:
		if _, err := e.store.UpdateAgreement(cmd.TargetID, cmd.Text); err != nil {
			return err
		}
		if _, err := e.markNeedsRotation("memory_updated"); err != nil {
			return err
		}
		e.emitMemoryChanged()
		return nil

	case model.CmdAddCognition:
		pinned := cmd.Pinned != nil && *cmd.Pinned
		raw, _ := json.Marshal(model.CognitionAddRequest{Text: cmd.Text, Reason: cmd.Reason, Pinned: pinned})
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionCognitionAdd, Params: raw,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdUpdateCognition:
		raw, _ := json.Marshal(model.CognitionUpdateRequest{Text: cmd.Text, Reason: cmd.Reason, Pinned: cmd.Pinned})
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionCognitionUpdate, TargetID: cmd.TargetID, Params: raw,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdRemoveCognition:
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionCognitionRemove, TargetID: cmd.TargetID,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdPinCognition:
		var targetPinned bool
		if cmd.Pinned != nil {
			targetPinned = *cmd.Pinned
		} else {
			existing, found, err := e.store.GetCognition(cmd.TargetID)
			if err != nil {
				return err
			}
			if !found {
				return storage.ErrNotFound
			}
			targetPinned = !existing.Pinned
		}
		if _, err := e.store.UpdateCognition(cmd.TargetID, "", cmd.Reason, cognitionSourceForCaller(caller), &targetPinned); err != nil {
			return err
		}
		if _, err := e.markNeedsRotation("memory_updated"); err != nil {
			return err
		}
		e.emitMemoryChanged()
		return nil

	case model.CmdAddReminder:
		fireAt, tzName, policy, err := e.resolveReminderScheduleWithOptions(cmd.FireAt, "", cmd.CronExpr, cmd.Timezone, cmd.MissedPolicy)
		if err != nil {
			return err
		}
		rem, err := e.store.AddReminderWithOptions(model.Reminder{
			Text:           cmd.Text,
			FireAt:         fireAt,
			CronExpr:       cmd.CronExpr,
			Timezone:       tzName,
			MissedPolicy:   policy,
			NeedsInference: cmd.NeedsInference,
			UnlessReply:    cmd.UnlessReply,
		})
		if err != nil {
			return err
		}
		e.emitReminderChanged(&rem)
		return nil

	case model.CmdPauseReminder:
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionReminderPause, TargetID: cmd.TargetID,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdResumeReminder:
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionReminderResume, TargetID: cmd.TargetID,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdDeleteReminder:
		_, execErr := e.ExecuteAction(context.Background(), caller, model.ActionInvokeRequest{
			Action: model.ActionReminderDelete, TargetID: cmd.TargetID,
		})
		if execErr != nil {
			return execErr
		}
		return nil

	case model.CmdProbeAgent:
		return e.probeAgentAsync(cmd.TargetID)

	case model.CmdAddCustomAgent:
		if cmd.CustomAgent == nil {
			return errors.New("core: custom_agent is required")
		}
		return e.addCustomAgent(*cmd.CustomAgent)

	case model.CmdRemoveCustomAgent:
		return e.removeCustomAgent(cmd.TargetID)

	default:
		return fmt.Errorf("core: unsupported command kind %q", cmd.Kind)
	}
}

func (e *Engine) setDreamCancel(fn context.CancelFunc) {
	e.dreamCancelMu.Lock()
	e.dreamCancel = fn
	e.dreamCancelMu.Unlock()
}

func (e *Engine) cancelActiveDream() {
	e.dreamCancelMu.Lock()
	fn := e.dreamCancel
	e.dreamCancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (e *Engine) applyConfigUpdate(next model.AppConfig, reason string) error {
	oldCfg := e.getConfig()
	next = model.RestoreRedactedSecrets(next, oldCfg)
	changed, effective := diffConfigFields(oldCfg, next)
	return e.applyConfigUpdateWithMeta(next, "owner", effective, reason, changed, 0)
}

func (e *Engine) applyConfigUpdateWithMeta(
	next model.AppConfig,
	source string,
	effective string,
	reason string,
	changedFields []string,
	rolledBackTo int64,
) error {
	return e.applyConfigUpdateWithOp(next, source, effective, reason, "", changedFields, rolledBackTo)
}

func (e *Engine) applyConfigUpdateWithOp(
	next model.AppConfig,
	source string,
	effective string,
	reason string,
	opID string,
	changedFields []string,
	rolledBackTo int64,
) error {
	oldCfg := e.getConfig()
	next = model.RestoreRedactedSecrets(next, oldCfg)

	if strings.TrimSpace(next.DataDir) == "" {
		next.DataDir = oldCfg.DataDir
	}
	if strings.TrimSpace(next.WorkspaceDir) == "" {
		next.WorkspaceDir = oldCfg.WorkspaceDir
	}
	if next.Harness.Kind == "" {
		next.Harness.Kind = model.HarnessClaude
	}
	if strings.TrimSpace(next.Theme) == "" {
		if oldCfg.Theme != "" {
			next.Theme = oldCfg.Theme
		} else {
			next.Theme = "system"
		}
	}
	next.Address = model.NormalizeAddress(next.Address)
	next.FontSize = model.ClampFontSize(next.FontSize)
	next.FontFamily = strings.TrimSpace(next.FontFamily)
	if next.HarnessPolicies == nil && len(oldCfg.HarnessPolicies) > 0 {
		next.HarnessPolicies = model.CloneHarnessPolicies(oldCfg.HarnessPolicies)
	}

	if err := model.SaveConfig(e.configPath, next); err != nil {
		return fmt.Errorf("core: save config: %w", err)
	}

	if next.WorkspaceDir != oldCfg.WorkspaceDir || next.Address != oldCfg.Address || next.Persona != oldCfg.Persona || next.EnableDeepUI != oldCfg.EnableDeepUI {
		if err := persona.SyncWorkspaceFilesWithOptions(next.WorkspaceDir, persona.WorkspaceOptions{
			Address:      next.Address,
			Persona:      next.Persona,
			EnableDeepUI: next.EnableDeepUI,
		}); err != nil {
			return fmt.Errorf("core: sync workspace files: %w", err)
		}
	}

	e.cfgMu.Lock()
	e.cfg = cloneAppConfig(next)
	e.cfgMu.Unlock()

	// Only driver/model/command/env/workspace changes switch the running ACP
	// process and bump driverEpoch; next-turn-only fields such as Harness.Effort
	// must not cancel an active turn (V2-37, V2-43).
	harnessChanged := oldCfg.Harness.Kind != next.Harness.Kind ||
		oldCfg.Harness.Model != next.Harness.Model ||
		!reflect.DeepEqual(oldCfg.Harness.Command, next.Harness.Command) ||
		!reflect.DeepEqual(oldCfg.Harness.ExtraEnv, next.Harness.ExtraEnv) ||
		oldCfg.Harness.MagpieURL != next.Harness.MagpieURL ||
		oldCfg.Harness.MagpieKeyEnv != next.Harness.MagpieKeyEnv ||
		oldCfg.WorkspaceDir != next.WorkspaceDir
	if harnessChanged {
		rotReason := reason
		if oldCfg.Harness.Kind != next.Harness.Kind {
			rotReason = "harness_switched"
		}
		newEpoch := e.driverEpoch.Add(1)
		if _, err := e.updateSegmentState(func(st *model.SegmentState) {
			st.ACPSessionID = ""
			st.NeedsRotation = true
			st.RotationReason = rotReason
			st.DriverEpoch = newEpoch
			st.RequestedHarness = next.Harness.Kind
			st.RequestedModel = next.Harness.Model
			st.RequestedEffort = next.Harness.Effort
			st.ModelVerificationStatus = model.VerifyStatusPending
			st.ModelVerificationReason = ""
			st.WaitingReason = ""
		}); err != nil {
			return err
		}
		// Cancel only an in-flight turn from a superseded driver epoch without
		// blocking config acknowledgement (V2-37).
		e.cancelTurnForOlderEpoch(newEpoch)
		if e.acpMu.TryLock() {
			if e.acpClient != nil && e.acpClientEpoch < newEpoch {
				if seg, segErr := e.store.GetSegmentState(); segErr == nil && seg.SegmentID != "" && e.auth != nil {
					e.auth.RevokeAttempt(seg.SegmentID, "")
				}
				_ = e.closeACPClientLocked()
			}
			e.acpMu.Unlock()
		} else {
			_ = e.enqueueSwitchHarness(rotReason, newEpoch)
		}
		if e.store != nil {
			if resumed, rErr := e.store.ResumeWaitingQueueItems(); rErr == nil && resumed > 0 {
				e.signalTurn()
			}
		}
	}

	if len(changedFields) == 0 {
		changedFields, effective = diffConfigFields(oldCfg, next)
	}
	if strings.TrimSpace(effective) == "" {
		effective = "immediate"
	}
	if strings.TrimSpace(source) == "" {
		source = "owner"
	}
	ver := e.recordConfigRevision(next, source, effective, reason, changedFields, rolledBackTo)

	sanitizedCfg := model.SanitizeAppConfig(e.getConfig())
	e.broadcast(model.Event{
		Kind:      model.EventConfigChanged,
		Timestamp: e.now().UTC(),
		Config:    &sanitizedCfg,
		ConfigChange: &model.ConfigChangeMeta{
			Version:       ver,
			ChangedFields: slices.Clone(changedFields),
			Effective:     effective,
			Source:        source,
			OpID:          strings.TrimSpace(opID),
			Reason:        reason,
		},
	})
	if !reflect.DeepEqual(oldCfg.CustomAgents, next.CustomAgents) {
		agents := e.refreshAgents()
		e.emitAgentsUpdated(agents)
	}
	e.emitStatusChanged()
	return nil
}

func (e *Engine) ensureRunning() error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.closed {
		return ErrEngineClosed
	}
	if !e.started {
		return ErrEngineNotStarted
	}
	return nil
}

func (e *Engine) now() time.Time {
	return e.nowFn()
}

func (e *Engine) getConfig() model.AppConfig {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	return cloneAppConfig(e.cfg)
}

func (e *Engine) updateSegmentState(fn func(*model.SegmentState)) (model.SegmentState, error) {
	e.segMu.Lock()
	defer e.segMu.Unlock()

	st, err := e.store.GetSegmentState()
	if err != nil {
		return model.SegmentState{}, err
	}
	fn(&st)
	if err := e.store.SaveSegmentState(st); err != nil {
		return model.SegmentState{}, err
	}
	return st, nil
}

func (e *Engine) markNeedsRotation(reason string) (model.SegmentState, error) {
	return e.updateSegmentState(func(st *model.SegmentState) {
		st.NeedsRotation = true
		if strings.TrimSpace(reason) != "" {
			st.RotationReason = strings.TrimSpace(reason)
		}
	})
}

func (e *Engine) runtimeStatus() model.RuntimeStatus {
	cfg := e.getConfig()

	e.turnMu.RLock()
	busy := e.busy
	agentStarting := e.agentStarting
	turnPhase := e.turnPhase
	activeClient := e.activeClient
	lastErr := e.lastError
	e.turnMu.RUnlock()
	if turnPhase == "" {
		turnPhase = model.TurnPhaseIdle
	}

	agentConnected := activeClient != nil && activeClient.Alive()
	browserConnected := e.browser != nil && e.browser.Connected()

	connectedClients, notifiableClients := e.ClientCounts()
	status := model.RuntimeStatus{
		InstanceID:        e.InstanceID(),
		LastEventSeq:      e.LastEventSeq(),
		ConnectedClients:  connectedClients,
		NotifiableClients: notifiableClients,
		ActiveBranchRef:   "main",
		Busy:              busy,
		AgentConnected:    agentConnected,
		AgentStarting:     agentStarting,
		BrowserConnected:  browserConnected,
		Harness:           cfg.Harness.Kind,
		Model:             cfg.Harness.Model,
		TurnPhase:         turnPhase,
		IPCAddr:           e.IPCInfo().Addr,
		LastError:         lastErr,
	}

	if e.store != nil {
		if seg, err := e.store.GetSegmentState(); err == nil {
			status.SegmentID = seg.SegmentID
			status.ACPSessionID = seg.ACPSessionID
			status.TurnCount = seg.TurnCount
			status.EstimatedTokens = seg.EstimatedTokens
			status.ActualHarness = seg.ActualHarness
			status.ActualModel = seg.ActualModel
			status.ActualEffort = seg.ActualEffort
			status.ModelVerificationStatus = seg.ModelVerificationStatus
			status.WaitingReason = seg.WaitingReason
			if seg.Harness != "" && status.Harness == "" {
				status.Harness = seg.Harness
			}
		}
		if pending, err := e.store.PendingQueueCount(); err == nil {
			status.PendingQueue = pending
		}
		if waiting, err := e.store.WaitingQueueCount(); err == nil {
			status.WaitingQueue = waiting
		}
		if pendingNotifs, err := e.store.PendingViewNotificationCount(); err == nil {
			status.PendingNotifications = pendingNotifs
		}
		if pendingView, err := e.store.PendingViewReminderCount(); err == nil {
			status.PendingViewReminders = pendingView
		}
	}
	if status.WaitingReason == "" && e.concurrency != nil {
		if fgWait := e.concurrency.ForegroundWaitReason(); fgWait != "" {
			status.WaitingReason = fgWait
		}
	}
	return status
}

func (e *Engine) isBusy() bool {
	e.turnMu.RLock()
	defer e.turnMu.RUnlock()
	return e.busy
}

func (e *Engine) setLastError(msg string) {
	e.turnMu.Lock()
	e.lastError = msg
	e.turnMu.Unlock()
}

func (e *Engine) broadcastDeliverCount(ev model.Event) int {
	return e.broadcastWithCount(ev)
}

func (e *Engine) closeSubscribers() {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	if e.subsClosed {
		return
	}
	e.subsClosed = true
	for id, sub := range e.subscribers {
		delete(e.subscribers, id)
		close(sub.ch)
	}
}

func (e *Engine) emitStatusChanged() {
	st := e.runtimeStatus()
	e.broadcast(model.Event{
		Kind:      model.EventStatusChanged,
		Timestamp: e.now().UTC(),
		Status:    &st,
	})
}

func (e *Engine) emitMemoryChanged() {
	snap := e.Snapshot()
	e.broadcast(model.Event{
		Kind:      model.EventMemoryChanged,
		Timestamp: e.now().UTC(),
		Snapshot:  &snap,
	})
}

func (e *Engine) emitReminderChanged(rem *model.Reminder) {
	e.emitReminderChangedWithTrigger(rem, nil)
}

func (e *Engine) emitReminderChangedWithTrigger(rem *model.Reminder, trig *model.ReminderTrigger) {
	snap := e.Snapshot()
	var copyRem *model.Reminder
	if rem != nil {
		r := *rem
		copyRem = &r
	}
	var copyTrig *model.ReminderTrigger
	if trig != nil {
		t := *trig
		copyTrig = &t
	}
	e.broadcast(model.Event{
		Kind:      model.EventReminderChanged,
		Timestamp: e.now().UTC(),
		Reminder:  copyRem,
		Trigger:   copyTrig,
		Snapshot:  &snap,
	})
}

func (e *Engine) emitError(errMsg string) {
	e.setLastError(errMsg)
	e.broadcast(model.Event{
		Kind:      model.EventError,
		Timestamp: e.now().UTC(),
		Error:     errMsg,
	})
}

// DriverEpoch returns the current monotonic harness/driver generation (V2-37).
func (e *Engine) DriverEpoch() uint64 {
	return e.driverEpoch.Load()
}

// TurnPhase returns the current foreground turn phase without contending on acpMu (D163).
func (e *Engine) TurnPhase() model.TurnPhase {
	e.turnMu.RLock()
	defer e.turnMu.RUnlock()
	if e.turnPhase == "" {
		return model.TurnPhaseIdle
	}
	return e.turnPhase
}

// CanPreemptActiveTurn reports whether a wakeup event with the given role is
// eligible to preempt the active foreground turn (D163). Non-human events
// (reminders, dreams, background notifications) always return false, and even
// master events only preempt during streaming_debounce before construction begins.
func (e *Engine) CanPreemptActiveTurn(role model.WakeupRole) bool {
	if !role.CanPreemptForeground() {
		return false
	}
	return e.TurnPhase() == model.TurnPhaseStreamingDebounce
}

// WithdrawPendingMessage cancels a queued, waiting, or in-flight master message
// by its msg_id without blocking on any active model turn (V2-36). Returns
// storage.ErrNotFound for unknown IDs and ErrMessageNotWithdrawable if the
// message was already delivered.
func (e *Engine) WithdrawPendingMessage(msgID string) error {
	if err := e.ensureRunning(); err != nil {
		return err
	}
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return errors.New("core: target_id (msg_id) is required")
	}
	cancelled, changed, err := e.store.WithdrawOwnerMessage(msgID)
	if err != nil {
		return err
	}
	for _, r := range changed {
		e.emitReminderChanged(&r)
	}
	concCancelled := 0
	if e.concurrency != nil {
		concCancelled = e.concurrency.CancelQueuedByRef(msgID)
	}
	e.turnMu.RLock()
	matchesActive := e.activeMsgID == msgID
	e.turnMu.RUnlock()
	if cancelled == 0 && concCancelled == 0 && !matchesActive {
		status, found, sErr := e.store.QueueStatusByRef(msgID)
		if sErr != nil {
			return sErr
		}
		if !found {
			return storage.ErrNotFound
		}
		if status == model.QueueCancelled {
			return nil
		}
		return ErrMessageNotWithdrawable
	}
	if matchesActive {
		e.cancelCurrentTurn()
	}
	e.emitStatusChanged()
	return nil
}

func (e *Engine) withdrawnRefIDs() map[string]struct{} {
	if e.store == nil {
		return nil
	}
	refs, err := e.store.CancelledRefIDs()
	if err != nil {
		return nil
	}
	return refs
}

func (e *Engine) isMessageWithdrawn(msgID string) bool {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return false
	}
	refs := e.withdrawnRefIDs()
	_, ok := refs[msgID]
	return ok
}

// NotifyDriverAvailable resumes all queue items parked in waiting_driver state
// in their original FIFO order without resurrecting cancelled items (V2-36).
func (e *Engine) NotifyDriverAvailable() (int, error) {
	e.reviewPending.Store(true)
	if err := e.ensureRunning(); err != nil {
		return 0, err
	}
	resumed, err := e.store.ResumeWaitingQueueItems()
	if err != nil {
		return 0, err
	}
	if resumed > 0 {
		e.signalTurn()
		e.emitStatusChanged()
	}
	return resumed, nil
}

// BeginWriteIntent records a durable write intent before dispatch and advances
// an active streaming_debounce turn into constructing phase only once persisted (V2-12, D163).
func (e *Engine) BeginWriteIntent(rec model.WriteIntentRecord) (model.WriteIntentRecord, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WriteIntentRecord{}, err
	}
	created, err := e.store.BeginWriteIntent(rec)
	if err != nil {
		return model.WriteIntentRecord{}, err
	}
	e.transitionTurnPhase(model.TurnPhaseStreamingDebounce, model.TurnPhaseConstructing)
	return created, nil
}

// MarkWriteIntentDispatched transitions a pending write intent to dispatched_unverified.
func (e *Engine) MarkWriteIntentDispatched(key string) error {
	if err := e.ensureRunning(); err != nil {
		return err
	}
	return e.store.MarkWriteIntentDispatched(key)
}

// ConfirmWriteIntent records receipt evidence and marks a write intent confirmed.
func (e *Engine) ConfirmWriteIntent(key, evidence string) error {
	if err := e.ensureRunning(); err != nil {
		return err
	}
	return e.store.ConfirmWriteIntent(key, evidence)
}

// CancelWriteIntent marks an unconfirmed write intent cancelled.
func (e *Engine) CancelWriteIntent(key, reason string) error {
	if err := e.ensureRunning(); err != nil {
		return err
	}
	return e.store.CancelWriteIntent(key, reason)
}

// CheckUnverifiedIntent reports whether a dispatched_unverified intent blocks
// duplicate writes to the given (action, targetID) pair.
func (e *Engine) CheckUnverifiedIntent(action, targetID string) (model.WriteIntentRecord, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WriteIntentRecord{}, false, err
	}
	return e.store.HasUnverifiedIntentForTarget(action, targetID)
}

func cloneAppConfig(in model.AppConfig) model.AppConfig {
	out := in
	out.Harness = cloneHarnessConfig(in.Harness)
	out.HarnessPolicies = model.CloneHarnessPolicies(in.HarnessPolicies)
	out.CustomAgents = cloneCustomAgents(in.CustomAgents)
	return out
}

func cloneHarnessConfig(in model.HarnessConfig) model.HarnessConfig {
	out := in
	if len(in.Command) > 0 {
		out.Command = make([]string, len(in.Command))
		copy(out.Command, in.Command)
	}
	if len(in.ExtraEnv) > 0 {
		out.ExtraEnv = make(map[string]string, len(in.ExtraEnv))
		for k, v := range in.ExtraEnv {
			out.ExtraEnv[k] = v
		}
	}
	return out
}
