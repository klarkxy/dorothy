package core

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func TestTurnWorkerLoopRunMainWaitingDriverYieldsToWakeTurn(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	var (
		driverOnline atomic.Bool
		startCalls   atomic.Int32
		armInject    atomic.Bool
		injected     atomic.Bool
		engPtr       atomic.Pointer[Engine]
	)

	factory := &p204FakeFactory{
		onStart: func(c *p204FakeClient, opts acpclient.StartOptions) error {
			startCalls.Add(1)
			if !driverOnline.Load() {
				// Drain any stale wakeTurn signal from initial CmdSendMessage so
				// we strictly observe whether turnWorkerLoop parks on e.wakeTurn
				// after this runMain turn finishes with a waiting-driver error.
				if e := engPtr.Load(); e != nil {
					select {
					case <-e.wakeTurn:
					default:
					}
				}
				armInject.Store(true)
				return errors.New("acp driver offline")
			}
			return nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
		Now: func() time.Time {
			// Inject a pending runMain item directly into the store without
			// signaling e.wakeTurn right after ParkPendingMatching and
			// ParkQueueItem have finalized item 1 (during emitStatusChanged,
			// before doneCh closes). If turnWorkerLoop fails to break out of
			// the inner drain loop on waiting-driver, it will immediately
			// re-claim and invoke Start() again instead of parking on wakeTurn.
			if armInject.Load() && !injected.Load() {
				if e := engPtr.Load(); e != nil && e.store != nil {
					items, listErr := e.store.ListQueueItems()
					if listErr == nil {
						for _, it := range items {
							if it.Kind == model.QueueMasterMessage && it.Status == model.QueueWaitingDriver {
								if injected.CompareAndSwap(false, true) {
									_, _, _ = e.store.EnqueueOwnerMessage(
										masterMessagePayload{MsgID: "msg-injected", Text: "second-offline-msg"},
										"msg-injected",
										e.currentSegmentID(),
										e.driverEpoch.Load(),
										"main",
										"",
										"second-offline-msg",
									)
								}
								break
							}
						}
					}
				}
			}
			return time.Now()
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engPtr.Store(eng)
	// Prevent slot-release callbacks from re-signaling wakeTurn when the failed
	// foreground turn releases its lease, isolating the drain-loop break check.
	eng.Concurrency().SetOnSlotFreed(nil)

	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "first-offline-msg"}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for !injected.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for first turn to park in QueueWaitingDriver (startCalls=%d)", startCalls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Give turnWorkerLoop time to either yield to e.wakeTurn (expected) or
	// mistakenly loop back into ClaimNextInferenceStrictFIFO (bug).
	time.Sleep(150 * time.Millisecond)

	if got := startCalls.Load(); got != 1 {
		t.Fatalf("turnWorkerLoop issued extra claim/start attempt instead of yielding to wakeTurn: got %d start calls, want 1", got)
	}

	items, err := eng.store.ListQueueItems()
	if err != nil {
		t.Fatalf("ListQueueItems: %v", err)
	}
	var waitingAttempts, pendingAttempts int
	var sawWaiting, sawPending bool
	for _, it := range items {
		if it.Kind != model.QueueMasterMessage {
			continue
		}
		switch it.Status {
		case model.QueueWaitingDriver:
			sawWaiting = true
			waitingAttempts = it.Attempts
		case model.QueuePending:
			sawPending = true
			pendingAttempts = it.Attempts
		}
	}
	if !sawWaiting || waitingAttempts != 1 {
		t.Fatalf("expected first item parked in QueueWaitingDriver with Attempts=1, got sawWaiting=%v attempts=%d items=%+v", sawWaiting, waitingAttempts, items)
	}
	if !sawPending || pendingAttempts != 0 {
		t.Fatalf("expected injected item to remain untouched in QueuePending with Attempts=0 while parked on wakeTurn, got sawPending=%v attempts=%d items=%+v", sawPending, pendingAttempts, items)
	}

	// Once the driver becomes available and NotifyDriverAvailable signals
	// wakeTurn, both items should drain cleanly in FIFO order.
	driverOnline.Store(true)
	if _, err := eng.NotifyDriverAvailable(); err != nil {
		t.Fatalf("NotifyDriverAvailable: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for len(factory.allPrompts()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for resumed prompts, got %d", len(factory.allPrompts()))
		}
		time.Sleep(15 * time.Millisecond)
	}

	prompts := factory.allPrompts()
	if len(prompts) != 2 {
		t.Fatalf("expected 2 resumed prompts, got %d", len(prompts))
	}
	if !strings.Contains(prompts[0].Text, "first-offline-msg") {
		t.Fatalf("expected first resumed prompt to contain %q, got %q", "first-offline-msg", prompts[0].Text)
	}
	if !strings.Contains(prompts[1].Text, "second-offline-msg") {
		t.Fatalf("expected second resumed prompt to contain %q, got %q", "second-offline-msg", prompts[1].Text)
	}
}
