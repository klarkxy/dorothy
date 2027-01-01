package core

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
)

const (
	ipcTokenBytes       = 32
	maxIPCRequestBytes  = 2 << 20 // 2 MiB
	defaultHistoryLimit = 20
)

func (e *Engine) startIPCLocked(dataDir string) error {
	token, err := generateHexToken(ipcTokenBytes)
	if err != nil {
		return fmt.Errorf("core: generate ipc token: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("core: listen ipc 127.0.0.1:0: %w", err)
	}

	info := model.IPCInfo{
		Addr:       "http://" + ln.Addr().String(),
		Token:      token,
		PID:        os.Getpid(),
		InstanceID: e.instanceID,
		StartedAt:  e.now().UTC(),
	}

	ipcPath := filepath.Join(dataDir, "ipc.json")
	if err := writeIPCInfoAtomic(ipcPath, info); err != nil {
		_ = ln.Close()
		return fmt.Errorf("core: write ipc.json: %w", err)
	}

	e.ipcListener = ln
	e.ipcPath = ipcPath
	e.ipcInfoMu.Lock()
	e.ipcInfo = info
	e.ipcInfoMu.Unlock()
	if e.auth == nil {
		e.auth = newAuthRegistry(e.standalone, e.ownerToken)
	}
	e.auth.setIPCToken(token)

	mux := http.NewServeMux()
	e.registerIPCRoutes(mux)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	e.ipcServer = srv

	go func() {
		_ = srv.Serve(ln)
	}()

	return nil
}

type authedIPCHandler func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity)

func (e *Engine) withCallerAuth(next authedIPCHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, authErr := e.auth.AuthenticateBearer(r.Header.Get("Authorization"))
		if authErr != nil {
			writeIPCError(w, authErr.Status, authErr.Code, authErr.Message)
			return
		}
		next(w, r, caller)
	}
}

func (e *Engine) invokeHTTPAction(
	w http.ResponseWriter,
	r *http.Request,
	caller model.CallerIdentity,
	action model.ActionName,
	targetID string,
	params any,
	successStatus int,
	unwrapData bool,
) {
	var rawParams json.RawMessage
	if params != nil {
		switch v := params.(type) {
		case json.RawMessage:
			rawParams = v
		case []byte:
			rawParams = json.RawMessage(v)
		default:
			encoded, err := json.Marshal(v)
			if err != nil {
				writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			rawParams = encoded
		}
	}

	ws := strings.TrimSpace(r.Header.Get("X-Dorothy-Workspace"))
	if ws == "" {
		ws = strings.TrimSpace(r.URL.Query().Get("workspace"))
	}

	invokeReq := model.ActionInvokeRequest{
		Action:         action,
		TargetID:       targetID,
		Workspace:      ws,
		ClientID:       strings.TrimSpace(r.Header.Get("X-Dorothy-Client-ID")),
		RequestID:      strings.TrimSpace(r.Header.Get("X-Dorothy-Request-ID")),
		ClaimedCaller:  r.Header.Get("X-Dorothy-Caller"),
		ClaimedSegment: r.Header.Get("X-Dorothy-Segment"),
		Params:         rawParams,
	}
	if ev, ok := parseExpectedVersionHeader(r); ok {
		invokeReq.ExpectedVersion = &ev
	}

	resp, execErr := e.ExecuteAction(r.Context(), caller, invokeReq)
	if execErr != nil {
		writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
		return
	}
	if resp.Replayed {
		w.Header().Set("X-Dorothy-Replayed", "true")
	}
	if unwrapData {
		writeIPCJSON(w, successStatus, resp.Data)
		return
	}
	writeIPCJSON(w, successStatus, resp)
}

func readRawIPCBody(r *http.Request, required bool) (json.RawMessage, *ActionExecError) {
	if r.Body == nil {
		if required {
			return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: "request body is empty"}
		}
		return nil, nil
	}
	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIPCRequestBytes))
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: fmt.Sprintf("read body: %v", err)}
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		if required {
			return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: "request body is empty"}
		}
		return nil, nil
	}
	var probe any
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: fmt.Sprintf("parse json: %v", err)}
	}
	return json.RawMessage(body), nil
}

func (e *Engine) registerIPCRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/health", e.handleIPCHealth)

	mux.HandleFunc("GET /v1/actions", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/actions/invoke", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		hdrCaller := r.Header.Get("X-Dorothy-Caller")
		hdrSegment := r.Header.Get("X-Dorothy-Segment")
		hdrWorkspace := strings.TrimSpace(r.Header.Get("X-Dorothy-Workspace"))
		hdrClientID := strings.TrimSpace(r.Header.Get("X-Dorothy-Client-ID"))
		hdrRequestID := strings.TrimSpace(r.Header.Get("X-Dorothy-Request-ID"))
		if spoofErr := e.auth.VerifyIdentityClaims(caller, hdrCaller, hdrSegment); spoofErr != nil {
			writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
			return
		}
		var req model.ActionInvokeRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if req.ClaimedCaller == "" {
			req.ClaimedCaller = hdrCaller
		}
		if req.ClaimedSegment == "" {
			req.ClaimedSegment = hdrSegment
		}
		if req.Workspace == "" {
			req.Workspace = hdrWorkspace
		}
		if req.ClientID == "" {
			req.ClientID = hdrClientID
		}
		if req.RequestID == "" {
			req.RequestID = hdrRequestID
		}
		if req.ExpectedVersion == nil {
			if ev, ok := parseExpectedVersionHeader(r); ok {
				req.ExpectedVersion = &ev
			}
		}
		resp, execErr := e.ExecuteAction(r.Context(), caller, req)
		if execErr != nil {
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		if resp.Replayed {
			w.Header().Set("X-Dorothy-Replayed", "true")
		}
		writeIPCJSON(w, http.StatusOK, resp)
	}))
	e.registerReflexRoutes(mux)
	e.registerReflexRuleRoutes(mux)
	e.registerGV06Routes(mux)
	e.registerGV07Routes(mux)

	mux.HandleFunc("GET /v1/status", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionStatusGet, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/agents", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionAgentList, "", nil, http.StatusOK, true)
	}))

	mux.HandleFunc("GET /v1/config", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionConfigGet, "", map[string]string{
			"branch": strings.TrimSpace(r.URL.Query().Get("branch")),
			"key":    strings.TrimSpace(r.URL.Query().Get("key")),
		}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/config", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionConfigSet, "", raw, http.StatusOK, false)
	}))
	mux.HandleFunc("POST /v1/config/secret", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		if e.standalone && caller.Kind != model.CallerOwnerClient {
			writeIPCError(w, http.StatusForbidden, "owner_capability_required", "protected secret write in standalone mode requires DOROTHY_OWNER_TOKEN")
			return
		}
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		view, err := e.SetProtectedSecret(req.Key, req.Value)
		if err != nil {
			var execErr *ActionExecError
			if errors.As(err, &execErr) {
				writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
				return
			}
			writeIPCError(w, http.StatusBadRequest, "secret_write_failed", err.Error())
			return
		}
		writeIPCJSON(w, http.StatusOK, view)
	}))
	mux.HandleFunc("POST /v1/views/grants", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req struct {
			ViewID         string             `json:"view_id"`
			Workspace      string             `json:"workspace,omitempty"`
			AllowedActions []model.ActionName `json:"allowed_actions"`
			AllowedObjects []string           `json:"allowed_objects,omitempty"`
		}
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if strings.TrimSpace(req.ViewID) == "" {
			writeIPCError(w, http.StatusBadRequest, "invalid_request", "view_id is required")
			return
		}
		// Never allow a caller to mint a view grant with actions exceeding its own authority.
		effectiveActions := make([]model.ActionName, 0, len(req.AllowedActions))
		for _, act := range req.AllowedActions {
			spec, ok := model.LookupActionSpec(act)
			if !ok {
				continue
			}
			if e.auth.AuthorizeAction(caller, spec, req.Workspace, "", "", "") == nil {
				effectiveActions = append(effectiveActions, act)
			}
		}
		ident, tok, err := e.IssueSystemViewGrant(req.ViewID, req.Workspace, effectiveActions, req.AllowedObjects)
		if err != nil {
			writeIPCError(w, http.StatusInternalServerError, "grant_error", err.Error())
			return
		}
		writeIPCJSON(w, http.StatusCreated, map[string]any{
			"identity": ident,
			"token":    tok,
		})
	}))
	mux.HandleFunc("POST /v1/views/grants/revoke", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		e.RevokeSystemViewGrant(req.Token)
		writeIPCJSON(w, http.StatusOK, map[string]any{"revoked": true})
	}))
	mux.HandleFunc("POST /v1/messages/{id}/withdraw", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionMessageWithdraw, r.PathValue("id"), nil, http.StatusOK, false)
	}))

	mux.HandleFunc("GET /v1/agreements", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionAgreementList, "", map[string]bool{"all": parseBoolQuery(r, "all")}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/agreements", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionAgreementAdd, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/agreements/{id}/remove", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionAgreementRemove, r.PathValue("id"), nil, http.StatusOK, true)
	}))

	mux.HandleFunc("GET /v1/cognitions", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionCognitionList, "", map[string]bool{"all": parseBoolQuery(r, "all")}, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/cognitions/{id}/history", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionCognitionHistory, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/cognitions", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionCognitionAdd, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/cognitions/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionCognitionUpdate, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/cognitions/{id}/remove", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionCognitionRemove, r.PathValue("id"), nil, http.StatusOK, true)
	}))

	mux.HandleFunc("GET /v1/history/recent", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHistoryRecent, "", map[string]int{"limit": parseLimitQuery(r, defaultHistoryLimit)}, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/history/search", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHistorySearch, "", map[string]any{
			"query": r.URL.Query().Get("q"),
			"limit": parseLimitQuery(r, defaultHistoryLimit),
		}, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/history/msg/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHistoryGet, r.PathValue("id"), nil, http.StatusOK, true)
	}))

	mux.HandleFunc("GET /v1/reminders", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionReminderList, "", map[string]bool{"all": parseBoolQuery(r, "all")}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/reminders", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionReminderAdd, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/reminders/{id}/pause", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionReminderPause, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/reminders/{id}/resume", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionReminderResume, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/reminders/{id}/delete", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionReminderDelete, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/reminders/triggers", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		remID := strings.TrimSpace(r.URL.Query().Get("reminder_id"))
		e.invokeHTTPAction(w, r, caller, model.ActionReminderTriggers, remID, map[string]any{
			"reminder_id":  remID,
			"pending_view": parseBoolQuery(r, "pending_view"),
			"limit":        parseLimitQuery(r, 0),
		}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/reminders/triggers/{id}/ack", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionReminderAck, r.PathValue("id"), nil, http.StatusOK, true)
	}))

	mux.HandleFunc("GET /v1/tasks/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionTaskGet, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/report", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskReport, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/complete", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionTaskComplete, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/dream/candidates", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionDreamCandidate, "", raw, http.StatusCreated, true)
	}))

	e.registerHarnessPolicyRoutes(mux)
	e.registerClientAndSyncRoutes(mux)
	e.registerWorkspaceAndTaskRoutes(mux)
	e.registerSegmentRoutes(mux)

	if e.standalone {
		e.registerLocalRoutes(mux, e.ownerToken)
	} else {
		mux.HandleFunc("POST /v1/browser/action", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
			raw, err := readRawIPCBody(r, true)
			if err != nil {
				writeIPCError(w, err.Status, err.Code, err.Message)
				return
			}
			e.invokeHTTPAction(w, r, caller, model.ActionBrowserAction, "", raw, http.StatusOK, true)
		}))
		mux.HandleFunc("POST /v1/segment/rotate", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
			raw, err := readRawIPCBody(r, false)
			if err != nil {
				writeIPCError(w, err.Status, err.Code, err.Message)
				return
			}
			e.invokeHTTPAction(w, r, caller, model.ActionSegmentRotate, "", raw, http.StatusOK, true)
		}))
		mux.HandleFunc("POST /v1/dream/trigger", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
			e.invokeHTTPAction(w, r, caller, model.ActionDreamTrigger, "", nil, http.StatusOK, true)
		}))
	}

	e.registerCapabilityRoutes(mux)
	e.registerWorkflowRoutes(mux)
}

func (e *Engine) handleIPCHealth(w http.ResponseWriter, r *http.Request) {
	writeIPCJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"pid":            os.Getpid(),
		"instance_id":    e.InstanceID(),
		"last_event_seq": e.LastEventSeq(),
		"standalone":     e.standalone,
	})
}

func authorizeBearer(header, expectedToken string) bool {
	if !strings.HasPrefix(header, "Bearer ") {
		return false
	}
	got := strings.TrimPrefix(header, "Bearer ")
	if len(got) != len(expectedToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expectedToken)) == 1
}

func generateHexToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func writeIPCInfoAtomic(path string, info model.IPCInfo) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".ipc-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func decodeIPCJSON(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIPCRequestBytes))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return errors.New("request body is empty")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("parse json: %w", err)
	}
	return nil
}

func writeIPCJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeIPCError(w http.ResponseWriter, status int, code, msg string) {
	writeIPCErrorWithDetails(w, status, code, msg, nil)
}

func writeIPCErrorWithDetails(w http.ResponseWriter, status int, code, msg string, details any) {
	writeIPCJSON(w, status, model.IPCError{
		Code:    code,
		Error:   msg,
		Details: details,
	})
}

func parseBoolQuery(r *http.Request, name string) bool {
	v := strings.TrimSpace(strings.ToLower(r.URL.Query().Get(name)))
	return v == "true" || v == "1" || v == "yes"
}

func parseLimitQuery(r *http.Request, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
