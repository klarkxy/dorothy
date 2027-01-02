package ui

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
)

type subscribeTestBridge struct {
	evCh        chan model.Event
	unsubCount  atomic.Int32
	unsubCalled chan struct{}
}

func newSubscribeTestBridge() *subscribeTestBridge {
	return &subscribeTestBridge{
		evCh:        make(chan model.Event, 4),
		unsubCalled: make(chan struct{}, 1),
	}
}

func (b *subscribeTestBridge) Send(model.Command) error {
	return nil
}

func (b *subscribeTestBridge) Snapshot() model.StateSnapshot {
	return model.StateSnapshot{}
}

func (b *subscribeTestBridge) Subscribe() (<-chan model.Event, func()) {
	return b.evCh, func() {
		b.unsubCount.Add(1)
		select {
		case b.unsubCalled <- struct{}{}:
		default:
		}
	}
}

func newTestKanbanAppForSubscribe(t *testing.T, bridge CoreBridge) *KanbanApp {
	t.Helper()
	st := NewState(bridge)
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar: st.Sidebar(),
		State:   st,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	return kb
}

func waitForUnsubscribe(t *testing.T, bridge *subscribeTestBridge) {
	t.Helper()
	select {
	case <-bridge.unsubCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bridge unsubscribe callback")
	}
}

func TestKanbanAppSubscribeToCoreUnsubscribesOnCancel(t *testing.T) {
	t.Run("context cancellation unsubscribes once and stop is a no-op", func(t *testing.T) {
		bridge := newSubscribeTestBridge()
		kb := newTestKanbanAppForSubscribe(t, bridge)

		ctx, cancel := context.WithCancel(context.Background())
		stop := kb.SubscribeToCore(ctx, bridge)

		cancel()
		waitForUnsubscribe(t, bridge)

		if got := bridge.unsubCount.Load(); got != 1 {
			t.Fatalf("expected unsubscribe to run once after ctx cancel, got %d", got)
		}

		// Subsequent stop() calls must be safe no-ops and must not invoke unsub again.
		stop()
		stop()
		if got := bridge.unsubCount.Load(); got != 1 {
			t.Fatalf("expected unsubscribe count to remain 1 after stop(), got %d", got)
		}
	})

	t.Run("closed event channel unsubscribes once and stop is a no-op", func(t *testing.T) {
		bridge := newSubscribeTestBridge()
		kb := newTestKanbanAppForSubscribe(t, bridge)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := kb.SubscribeToCore(ctx, bridge)

		close(bridge.evCh)
		waitForUnsubscribe(t, bridge)

		if got := bridge.unsubCount.Load(); got != 1 {
			t.Fatalf("expected unsubscribe to run once after evCh close, got %d", got)
		}

		stop()
		if got := bridge.unsubCount.Load(); got != 1 {
			t.Fatalf("expected unsubscribe count to remain 1 after stop(), got %d", got)
		}
	})

	t.Run("explicit stop unsubscribes once even when context later cancels", func(t *testing.T) {
		bridge := newSubscribeTestBridge()
		kb := newTestKanbanAppForSubscribe(t, bridge)

		ctx, cancel := context.WithCancel(context.Background())
		stop := kb.SubscribeToCore(ctx, bridge)

		stop()
		waitForUnsubscribe(t, bridge)
		cancel()
		stop()

		if got := bridge.unsubCount.Load(); got != 1 {
			t.Fatalf("expected unsubscribe to run once after explicit stop(), got %d", got)
		}
	})
}
