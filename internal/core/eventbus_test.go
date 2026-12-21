package core

import (
	"testing"
	"time"

	"dorothy/internal/model"
)

func BenchmarkEventBroadcast(b *testing.B) {
	e := &Engine{nowFn: time.Now, instanceID: "bench", eventLogCap: defaultEventBufferSize}
	ev := model.Event{Kind: model.EventTurnDelta, Turn: &model.TurnEvent{Type: model.TurnEventTextDelta, Text: "分片"}}
	b.ReportAllocs()
	for b.Loop() {
		e.broadcast(ev)
	}
}

func TestReplayWindowWrapAndLiveHandoff(t *testing.T) {
	for _, capacity := range []int{1, 3, 8, 31} {
		e := &Engine{nowFn: time.Now, instanceID: "test", eventLogCap: capacity, subscribers: make(map[uint64]*eventSubscriber)}
		for i := 0; i < capacity*4+2; i++ {
			br := "main"
			if i%2 == 1 {
				br = "topic"
			}
			e.broadcast(model.Event{Kind: model.EventStatusChanged, BranchRef: br})
			last := e.LastEventSeq()
			oldest := uint64(1)
			if last > uint64(capacity) {
				oldest = last - uint64(capacity) + 1
			}
			if oldest > 1 && !e.ReplayEvents(oldest-2, 0, "test", EventFilter{}).SnapshotRequired {
				t.Fatalf("expired cursor accepted at %d", last)
			}
			for _, filter := range []EventFilter{{}, {BranchRef: "topic"}} {
				got := e.ReplayEvents(oldest-1, 0, "test", filter)
				if got.SnapshotRequired || got.OldestSeq != oldest {
					t.Fatalf("window at %d: %+v", last, got)
				}
				idx := 0
				for seq := oldest; seq <= last; seq++ {
					if filter.BranchRef != "" && seq%2 == 1 {
						continue
					}
					if idx >= len(got.Events) || got.Events[idx].Seq != seq {
						t.Fatalf("replay at %d: want seq %d at %d, got %+v", last, seq, idx, got)
					}
					idx++
				}
				if idx != len(got.Events) {
					t.Fatalf("unexpected replay length at %d", last)
				}
				limited := e.ReplayEvents(oldest-1, 1, "test", filter)
				if len(limited.Events) != min(1, idx) || idx > 0 && limited.Events[0].Seq != got.Events[0].Seq {
					t.Fatalf("incorrect limit after filtering at %d", last)
				}
			}
		}
		cursor := e.LastEventSeq() - uint64(capacity)
		replay, gap, ch, stop := e.SubscribeFrom(cursor, "test", "client", false, EventFilter{})
		if gap || len(replay) != capacity {
			t.Fatalf("unexpected gap or length at %d", cursor)
		}
		for i, ev := range replay {
			if ev.Seq != cursor+uint64(i)+1 {
				t.Fatalf("disordered replay at %d", cursor)
			}
		}
		e.broadcast(model.Event{Kind: model.EventTurnDone})
		select {
		case live := <-ch:
			if live.Seq != replay[len(replay)-1].Seq+1 {
				t.Fatal("live handoff gap")
			}
		default:
			t.Fatal("missing live event")
		}
		stop()
	}
}

func TestSlowStreamReplaysFromLastDeliveredEvent(t *testing.T) {
	e := &Engine{nowFn: time.Now, instanceID: "test", subscribers: make(map[uint64]*eventSubscriber)}
	_, _, ch, stop := e.SubscribeFrom(0, "test", "stream", true, EventFilter{})
	defer stop()
	local, detach := e.Subscribe()
	defer detach()
	for range defaultSubscriberBuffer + 3 {
		e.broadcast(model.Event{Kind: model.EventTurnDelta})
	}
	e.broadcast(model.Event{Kind: model.EventTurnDone})
	var cursor uint64
	for range defaultSubscriberBuffer {
		ev, ok := <-ch
		if !ok || ev.Seq != cursor+1 {
			t.Fatal("unexpected gap before overflow")
		}
		cursor = ev.Seq
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("overrun stream did not end")
		}
	default:
		t.Fatal("slow stream remains open with an invisible cursor gap")
	}
	replay, gap, _, release := e.SubscribeFrom(cursor, "test", "stream", true, EventFilter{})
	defer release()
	if gap || len(replay) != 4 || replay[0].Seq != cursor+1 || replay[3].Kind != model.EventTurnDone {
		t.Fatalf("reconnect replay: %+v", replay)
	}
	// In-process consumers have no transport to reconnect. They must receive
	// a full-refresh signal even if there are no further events.
	var refresh bool
	for len(local) > 0 {
		ev := <-local
		if ev.Kind == model.EventSnapshot && ev.Snapshot == nil {
			refresh = true
		}
	}
	if !refresh {
		t.Fatal("missing overflow refresh signal")
	}
	e.broadcast(model.Event{Kind: model.EventStatusChanged})
	if ev := <-local; ev.Kind != model.EventStatusChanged {
		t.Fatalf("subscriber did not recover: %+v", ev)
	}
}
