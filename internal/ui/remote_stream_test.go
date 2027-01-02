package ui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestRemoteStreamSameInstanceReconnect(t *testing.T) {
	var streams atomic.Int32
	var snapshotSeq atomic.Uint64
	release := make(chan struct{})
	emit := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/clients/attach", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"client_id":"test","instance_id":"same"}`)
	})
	mux.HandleFunc("/v1/snapshot", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"instance_id":"same","last_event_seq":%d}`, snapshotSeq.Load())
	})
	mux.HandleFunc("/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if streams.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-emit:
		}
		_, _ = fmt.Fprint(w, "data: "+`{"seq":1,"instance_id":"same","kind":"reminder_notification","reminder":{"id":"r","text":"记得休息"}}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	rb, err := NewRemoteBridge(t.Context(), RemoteBridgeOptions{Addr: srv.URL, Token: "test", ReconnectInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rb.Close() }()
	st := NewState(rb)
	defer st.Shutdown()
	st.SetChatDraft("不丢失")
	ch, unsub := rb.Subscribe()
	defer unsub()
	applyNext := func() model.Event {
		t.Helper()
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("unexpected stream closure")
			}
			if st.ApplyEvent(ev) {
				st.Hydrate(rb.Snapshot())
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("no desktop event")
		}
		return model.Event{}
	}
	close(release)
	applyNext()
	if !st.CoreOffline() {
		t.Fatal("missing offline notification")
	}
	applyNext()
	if !rb.Connected() || st.CoreOffline() || st.ErrorBanner() != "" || st.ChatDraft() != "不丢失" {
		t.Fatal("idle reconnect did not recover draft and connection state")
	}
	// A diagnostic GET can see newer data than the stream. It is not an
	// acknowledgement of presentation to this subscriber.
	snapshotSeq.Store(1)
	if snap := rb.Snapshot(); snap.LastEventSeq != 1 {
		t.Fatal("missing diagnostic snapshot")
	}
	if rb.LastEventSeq() != 0 {
		t.Fatal("a snapshot read advanced the live stream cursor")
	}
	close(emit)
	if ev := applyNext(); ev.Kind != model.EventReminderNotification {
		t.Fatalf("lost reminder: %+v", ev)
	}
	if rb.LastEventSeq() != 1 {
		t.Fatal("stream cursor did not advance")
	}
}

func TestRemoteLocalSubscriberOverflow(t *testing.T) {
	rb := &RemoteBridge{subscribers: make(map[uint64]chan model.Event)}
	ch, stop := rb.Subscribe()
	defer stop()
	for range cap(ch) + 20 {
		rb.emitLocal(model.Event{Kind: model.EventTurnDelta})
	}
	rb.emitLocal(model.Event{Kind: model.EventTurnDone})
	refresh := 0
	for len(ch) > 0 {
		ev := <-ch
		if ev.Kind == model.EventSnapshot && ev.Snapshot == nil {
			refresh++
		}
	}
	if refresh != 1 {
		t.Fatalf("want one refresh for slow UI, got %d", refresh)
	}
}
