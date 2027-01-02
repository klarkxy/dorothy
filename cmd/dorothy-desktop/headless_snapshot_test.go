package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dorothy/internal/model"
	"dorothy/internal/ui"
)

func TestAttachedSnapshotDoesNotDependOnStreamBeforeEOF(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/clients/attach", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"client_id":"test","instance_id":"local"}`)
	})
	mux.HandleFunc("/v1/snapshot", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"instance_id":"local","last_event_seq":7}`)
	})
	mux.HandleFunc("/v1/commands", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) })
	mux.HandleFunc("/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	bridge, err := ui.NewRemoteBridge(t.Context(), ui.RemoteBridgeOptions{Addr: srv.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	input := strings.NewReader(strings.Repeat(`{"kind":"request_snapshot"}`+"\n", 2))
	if err := runHeadless(t.Context(), bridge, bridge.Close, input, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	for range 2 {
		var ev model.Event
		if err := dec.Decode(&ev); err != nil || ev.Kind != model.EventSnapshot || ev.Snapshot == nil || ev.Snapshot.InstanceID != "local" || ev.Seq != 7 {
			t.Fatalf("missing snapshot: %+v err=%v stderr=%s", ev, err, stderr.String())
		}
	}
	if dec.More() {
		t.Fatal("duplicate response")
	}
}
