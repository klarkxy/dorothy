package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
)

// AttachClient registers or refreshes a local CLI or desktop client session.
// Detaching releases only that client's registration and never stops Core (V2-45, V2-49).
func (e *Engine) AttachClient(req model.ClientAttachRequest) model.ClientAttachResponse {
	now := e.now().UTC()
	kind := req.Kind
	if kind == "" {
		kind = model.ClientKindCLI
	}
	branchRef := strings.TrimSpace(req.BranchRef)
	if branchRef == "" {
		branchRef = "main"
	}
	notifiable := true
	if req.Notifiable != nil {
		notifiable = *req.Notifiable
	}

	e.clientsMu.Lock()
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		e.nextClientID++
		clientID = fmt.Sprintf("%s-%04d", kind, e.nextClientID)
	}
	if existing, ok := e.clients[clientID]; ok {
		existing.Kind = kind
		if req.PID > 0 {
			existing.PID = req.PID
		}
		existing.BranchRef = branchRef
		existing.WorkspaceID = strings.TrimSpace(req.WorkspaceID)
		existing.Notifiable = notifiable
		existing.LastSeenAt = now
	} else {
		e.clients[clientID] = &model.ClientSession{
			ClientID:    clientID,
			Kind:        kind,
			PID:         req.PID,
			BranchRef:   branchRef,
			WorkspaceID: strings.TrimSpace(req.WorkspaceID),
			Notifiable:  notifiable,
			AttachedAt:  now,
			LastSeenAt:  now,
		}
	}
	e.clientsMu.Unlock()

	headSeg := e.currentSegmentID()
	var refVer int64 = 1
	if e.store != nil {
		if br, ok, err := e.store.GetBranch(branchRef); err == nil && ok {
			if br.HeadSegmentID != "" {
				headSeg = br.HeadSegmentID
			}
			refVer = br.RefVersion
		}
	}

	pendingNotifs := 0
	if e.store != nil {
		if n, err := e.store.PendingViewNotificationCount(); err == nil {
			pendingNotifs = n
		}
	}

	connected, notifCount := e.ClientCounts()
	return model.ClientAttachResponse{
		ClientID:             clientID,
		InstanceID:           e.InstanceID(),
		CorePID:              e.IPCInfo().PID,
		BranchRef:            branchRef,
		HeadSegmentID:        headSeg,
		RefVersion:           refVer,
		LastEventSeq:         e.LastEventSeq(),
		ConnectedClients:     connected,
		NotifiableClients:    notifCount,
		PendingNotifications: pendingNotifs,
	}
}

// DetachClient removes a local client session without stopping Core or cancelling any task (V2-45, V2-49).
func (e *Engine) DetachClient(clientID string) bool {
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return false
	}
	e.clientsMu.Lock()
	_, existed := e.clients[cid]
	delete(e.clients, cid)
	e.clientsMu.Unlock()
	return existed
}

// ListClients returns a snapshot of all currently attached local client sessions.
func (e *Engine) ListClients() []model.ClientSession {
	e.clientsMu.RLock()
	out := make([]model.ClientSession, 0, len(e.clients))
	for _, sess := range e.clients {
		out = append(out, *sess)
	}
	e.clientsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].AttachedAt.Equal(out[j].AttachedAt) {
			return out[i].AttachedAt.Before(out[j].AttachedAt)
		}
		return out[i].ClientID < out[j].ClientID
	})
	return out
}

func (e *Engine) markClientStreamOpened(clientID string, notifiable bool) {
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return
	}
	e.clientsMu.Lock()
	if e.clientStreams == nil {
		e.clientStreams = make(map[string]int)
	}
	e.clientStreams[cid]++
	if sess, ok := e.clients[cid]; ok {
		sess.LastSeenAt = e.now().UTC()
		if notifiable {
			sess.Notifiable = true
		}
	}
	e.clientsMu.Unlock()
}

// markClientStreamClosed drops a streaming client's Notifiable reachability when
// its last live SSE stream disconnects (e.g. abrupt process crash without /detach)
// so zero-client pending-view notification detection remains accurate (V2-46).
func (e *Engine) markClientStreamClosed(clientID string) {
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return
	}
	e.clientsMu.Lock()
	if e.clientStreams != nil {
		if n := e.clientStreams[cid]; n <= 1 {
			delete(e.clientStreams, cid)
			if sess, ok := e.clients[cid]; ok {
				sess.Notifiable = false
			}
		} else {
			e.clientStreams[cid] = n - 1
		}
	}
	e.clientsMu.Unlock()
}

func (e *Engine) countNotifiableClientsMerged(deliveredStreamClients, undeliveredStreamClients map[string]struct{}) int {
	e.clientsMu.RLock()
	defer e.clientsMu.RUnlock()

	seen := make(map[string]struct{}, len(deliveredStreamClients)+len(e.clients))
	for cid := range deliveredStreamClients {
		seen[cid] = struct{}{}
	}
	for cid, sess := range e.clients {
		if !sess.Notifiable {
			continue
		}
		if _, excluded := undeliveredStreamClients[cid]; excluded {
			continue
		}
		seen[cid] = struct{}{}
	}
	return len(seen)
}

// ClientCounts returns (connectedClients, notifiableClients), accounting for both
// in-process UI subscribers and attached remote CLI/desktop clients without double counting.
func (e *Engine) ClientCounts() (connected int, notifiable int) {
	inProcConn := 0
	inProcNotif := 0
	streamAll := make(map[string]struct{})
	streamNotif := make(map[string]struct{})

	e.subMu.RLock()
	for _, sub := range e.subscribers {
		if sub.clientID == "" {
			inProcConn++
			if sub.notifiable {
				inProcNotif++
			}
		} else {
			streamAll[sub.clientID] = struct{}{}
			if sub.notifiable {
				streamNotif[sub.clientID] = struct{}{}
			}
		}
	}
	e.subMu.RUnlock()

	e.clientsMu.RLock()
	for cid, sess := range e.clients {
		streamAll[cid] = struct{}{}
		if sess.Notifiable {
			streamNotif[cid] = struct{}{}
		}
	}
	e.clientsMu.RUnlock()

	return inProcConn + len(streamAll), inProcNotif + len(streamNotif)
}

func isLocalMasterClientCaller(caller model.CallerIdentity) bool {
	return caller.Kind == model.CallerOwnerClient || caller.Kind == model.CallerLocalCLI
}

func (e *Engine) requireLocalMasterClient(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) bool {
	if !isLocalMasterClientCaller(caller) {
		writeIPCError(w, http.StatusForbidden, "forbidden_caller", "endpoint is restricted to local CLI and desktop clients")
		return false
	}
	if spoofErr := e.auth.VerifyIdentityClaims(caller, r.Header.Get("X-Doro-Caller"), r.Header.Get("X-Doro-Segment")); spoofErr != nil {
		writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
		return false
	}
	return true
}

func (e *Engine) registerClientAndSyncRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/clients/attach", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req model.ClientAttachRequest
		if r.Body != nil {
			raw, err := readRawIPCBody(r, false)
			if err != nil {
				writeIPCError(w, err.Status, err.Code, err.Message)
				return
			}
			if len(raw) > 0 {
				if uErr := json.Unmarshal(raw, &req); uErr != nil {
					writeIPCError(w, http.StatusBadRequest, "invalid_json", uErr.Error())
					return
				}
			}
		}
		if req.ClientID == "" {
			req.ClientID = strings.TrimSpace(r.Header.Get("X-Doro-Client-ID"))
		}
		resp := e.AttachClient(req)
		writeIPCJSON(w, http.StatusOK, resp)
	}))

	mux.HandleFunc("POST /v1/clients/{id}/detach", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		cid := strings.TrimSpace(r.PathValue("id"))
		detached := e.DetachClient(cid)
		connected, notifiable := e.ClientCounts()
		writeIPCJSON(w, http.StatusOK, map[string]any{
			"client_id":          cid,
			"detached":           detached,
			"core_running":       true,
			"connected_clients":  connected,
			"notifiable_clients": notifiable,
		})
	}))

	mux.HandleFunc("GET /v1/clients", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		connected, notifiable := e.ClientCounts()
		pendingNotifs := 0
		if e.store != nil {
			if n, err := e.store.PendingViewNotificationCount(); err == nil {
				pendingNotifs = n
			}
		}
		writeIPCJSON(w, http.StatusOK, model.ClientListResponse{
			InstanceID:           e.InstanceID(),
			CorePID:              e.IPCInfo().PID,
			ConnectedClients:     connected,
			NotifiableClients:    notifiable,
			PendingNotifications: pendingNotifs,
			Clients:              e.ListClients(),
		})
	}))

	mux.HandleFunc("GET /v1/snapshot", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		writeIPCJSON(w, http.StatusOK, e.Snapshot())
	}))

	mux.HandleFunc("POST /v1/commands", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var cmd model.Command
		if err := decodeIPCJSON(r, &cmd); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if cmd.ClientID == "" {
			cmd.ClientID = strings.TrimSpace(r.Header.Get("X-Doro-Client-ID"))
		}
		if cmd.RequestID == "" {
			cmd.RequestID = strings.TrimSpace(r.Header.Get("X-Doro-Request-ID"))
		}
		if cmd.RequestID == "" && strings.TrimSpace(cmd.ID) != "" {
			cmd.RequestID = strings.TrimSpace(cmd.ID)
		}
		if cmd.ExpectedVersion == nil {
			if ev, ok := parseExpectedVersionHeader(r); ok {
				cmd.ExpectedVersion = &ev
			}
		}

		// Preserve P2-02/P2-03 standalone owner boundary: mutating commands in
		// standalone mode require DORO_OWNER_TOKEN (CallerOwnerClient) so the
		// discovery ipc.json token can never bypass /v1/local/* or auth.go guards.
		if e.standalone && caller.Kind != model.CallerOwnerClient && cmd.Kind != model.CmdRequestSnapshot {
			writeIPCError(w, http.StatusForbidden, "owner_capability_required", "mutating commands in standalone mode require DORO_OWNER_TOKEN")
			return
		}

		rawCmd, _ := json.Marshal(cmd)
		result, status, replayed, execErr := e.executeIdempotent(
			cmd.ClientID,
			cmd.RequestID,
			"command:"+string(cmd.Kind),
			cmd.TargetID,
			cmd.WorkspaceID,
			cmd.ExpectedVersion,
			rawCmd,
			func() (any, int, *ActionExecError) {
				if err := e.sendDirectWithCaller(caller, cmd); err != nil {
					var aErr *ActionExecError
					if errors.As(err, &aErr) {
						return nil, aErr.Status, aErr
					}
					return nil, http.StatusBadRequest, &ActionExecError{
						Status:  http.StatusBadRequest,
						Code:    "command_failed",
						Message: err.Error(),
					}
				}
				return map[string]any{
					"status":         "accepted",
					"kind":           cmd.Kind,
					"last_event_seq": e.LastEventSeq(),
					"instance_id":    e.InstanceID(),
				}, http.StatusAccepted, nil
			},
		)
		if execErr != nil {
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		if m, ok := result.(map[string]any); ok {
			out := make(map[string]any, len(m)+1)
			for k, v := range m {
				out[k] = v
			}
			out["replayed"] = replayed
			writeIPCJSON(w, status, out)
			return
		}
		writeIPCJSON(w, status, result)
	}))

	mux.HandleFunc("GET /v1/events", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		afterSeq, err := parseUint64Query(r, "after_seq")
		if err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_cursor", err.Error())
			return
		}
		limit := parseLimitQuery(r, 0)
		expectedInstance := strings.TrimSpace(r.URL.Query().Get("instance_id"))
		filter := EventFilter{
			BranchRef: strings.TrimSpace(r.URL.Query().Get("branch")),
			SegmentID: strings.TrimSpace(r.URL.Query().Get("segment")),
		}
		resp := e.ReplayEvents(afterSeq, limit, expectedInstance, filter)
		writeIPCJSON(w, http.StatusOK, resp)
	}))

	mux.HandleFunc("GET /v1/events/stream", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeIPCError(w, http.StatusInternalServerError, "streaming_unsupported", "response writer does not support streaming")
			return
		}
		afterSeq, err := parseUint64Query(r, "after_seq")
		if err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_cursor", err.Error())
			return
		}
		expectedInstance := strings.TrimSpace(r.URL.Query().Get("instance_id"))
		clientID := strings.TrimSpace(r.URL.Query().Get("client_id"))
		if clientID == "" {
			clientID = strings.TrimSpace(r.Header.Get("X-Doro-Client-ID"))
		}
		notifiable := true
		if rawNotif := strings.TrimSpace(r.URL.Query().Get("notifiable")); rawNotif != "" {
			notifiable = parseBoolQuery(r, "notifiable")
		}
		filter := EventFilter{
			BranchRef: strings.TrimSpace(r.URL.Query().Get("branch")),
			SegmentID: strings.TrimSpace(r.URL.Query().Get("segment")),
		}

		replay, snapshotRequired, ch, unsub := e.SubscribeFrom(afterSeq, expectedInstance, clientID, notifiable, filter)
		defer unsub()
		e.markClientStreamOpened(clientID, notifiable)
		defer e.markClientStreamClosed(clientID)

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		writeSSE := func(ev model.Event) bool {
			data, mErr := json.Marshal(ev)
			if mErr != nil {
				return false
			}
			if _, wErr := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, data); wErr != nil {
				return false
			}
			flusher.Flush()
			return true
		}

		var sentSeq uint64 = afterSeq
		if snapshotRequired {
			snap := e.Snapshot()
			snapEv := model.Event{
				Seq:        snap.LastEventSeq,
				InstanceID: snap.InstanceID,
				Kind:       model.EventSnapshot,
				Timestamp:  e.now().UTC(),
				Snapshot:   &snap,
			}
			if !writeSSE(snapEv) {
				return
			}
			sentSeq = snap.LastEventSeq
		} else {
			for _, ev := range replay {
				if !writeSSE(ev) {
					return
				}
				if ev.Seq > sentSeq {
					sentSeq = ev.Seq
				}
			}
		}

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-e.runCtx.Done():
				return
			case <-keepalive.C:
				if _, wErr := fmt.Fprint(w, ": ping\n\n"); wErr != nil {
					return
				}
				flusher.Flush()
			case ev, open := <-ch:
				if !open {
					return
				}
				if ev.Seq > 0 && ev.Seq <= sentSeq {
					continue
				}
				if !writeSSE(ev) {
					return
				}
				if ev.Seq > sentSeq {
					sentSeq = ev.Seq
				}
			}
		}
	}))

	mux.HandleFunc("GET /v1/notifications/pending", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionNotificationList, "", map[string]bool{
			"all": parseBoolQuery(r, "all"),
		}, http.StatusOK, true)
	}))

	mux.HandleFunc("POST /v1/notifications/{id}/ack", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionNotificationAck, r.PathValue("id"), nil, http.StatusOK, true)
	}))
}

func parseUint64Query(r *http.Request, name string) (uint64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	return v, nil
}

func parseExpectedVersionHeader(r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.Header.Get("X-Doro-Expected-Version"))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
