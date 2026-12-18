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
	"dorothy/internal/storage"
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

	ownerToken, err := generateHexToken(ipcTokenBytes)
	if err != nil {
		return fmt.Errorf("core: generate owner IPC token: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("core: listen ipc 127.0.0.1:0: %w", err)
	}

	info := model.IPCInfo{
		Addr:      "http://" + ln.Addr().String(),
		Token:     token,
		PID:       os.Getpid(),
		StartedAt: e.now().UTC(),
	}

	ipcPath := filepath.Join(dataDir, "ipc.json")
	if err := writeIPCInfoAtomic(ipcPath, model.LocalIPCInfo{IPCInfo: info, OwnerToken: ownerToken}); err != nil {
		_ = ln.Close()
		return fmt.Errorf("core: write ipc.json: %w", err)
	}

	mux := http.NewServeMux()
	e.registerIPCRoutes(mux, token, ownerToken)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	e.ipcListener = ln
	e.ipcServer = srv
	e.ipcPath = ipcPath
	e.ipcInfoMu.Lock()
	e.ipcInfo = info
	e.ipcInfoMu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	return nil
}

func (e *Engine) registerIPCRoutes(mux *http.ServeMux, token, ownerToken string) {
	// Public health probe (no auth required per architecture.md §8.1).
	mux.HandleFunc("GET /v1/health", e.handleIPCHealth)

	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !authorizeBearer(r.Header.Get("Authorization"), token) {
				writeIPCError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
				return
			}
			next(w, r)
		}
	}

	mux.HandleFunc("GET /v1/status", auth(e.handleIPCStatus))
	mux.HandleFunc("GET /v1/agents", auth(e.handleIPCAgentsList))

	mux.HandleFunc("GET /v1/agreements", auth(e.handleIPCAgreementsList))
	mux.HandleFunc("POST /v1/agreements", auth(e.handleIPCAgreementsAdd))
	mux.HandleFunc("POST /v1/agreements/{id}/remove", auth(e.handleIPCAgreementsRemove))

	mux.HandleFunc("GET /v1/cognitions", auth(e.handleIPCCognitionsList))
	mux.HandleFunc("GET /v1/cognitions/{id}/history", auth(e.handleIPCCognitionsHistory))
	mux.HandleFunc("POST /v1/cognitions", auth(e.handleIPCCognitionsAdd))
	mux.HandleFunc("POST /v1/cognitions/{id}", auth(e.handleIPCCognitionsUpdate))
	mux.HandleFunc("POST /v1/cognitions/{id}/remove", auth(e.handleIPCCognitionsRemove))

	mux.HandleFunc("GET /v1/history/recent", auth(e.handleIPCHistoryRecent))
	mux.HandleFunc("GET /v1/history/search", auth(e.handleIPCHistorySearch))
	mux.HandleFunc("GET /v1/history/msg/{id}", auth(e.handleIPCHistoryGetByID))

	mux.HandleFunc("GET /v1/reminders", auth(e.handleIPCRemindersList))
	mux.HandleFunc("POST /v1/reminders", auth(e.handleIPCRemindersAdd))
	mux.HandleFunc("POST /v1/reminders/{id}/pause", auth(e.handleIPCRemindersPause))
	mux.HandleFunc("POST /v1/reminders/{id}/resume", auth(e.handleIPCRemindersResume))
	mux.HandleFunc("POST /v1/reminders/{id}/delete", auth(e.handleIPCRemindersDelete))

	mux.HandleFunc("POST /v1/browser/action", auth(e.handleIPCBrowserAction))
	mux.HandleFunc("POST /v1/segment/rotate", auth(e.handleIPCSegmentRotate))
	mux.HandleFunc("POST /v1/dream/trigger", auth(e.handleIPCDreamTrigger))
	e.registerLocalRoutes(mux, ownerToken)
}

func (e *Engine) handleIPCHealth(w http.ResponseWriter, r *http.Request) {
	writeIPCJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"pid": os.Getpid(),
	})
}

func (e *Engine) handleIPCStatus(w http.ResponseWriter, r *http.Request) {
	seg, _ := e.store.GetSegmentState()
	dream, _ := e.store.GetDreamState()
	ags, _ := e.store.ListAgreements(false)
	cogs, _ := e.store.ListCognitions(false)
	rems, _ := e.store.ListReminders(false)

	activeReminders := 0
	for _, rem := range rems {
		if rem.Status == model.ReminderActive {
			activeReminders++
		}
	}

	writeIPCJSON(w, http.StatusOK, model.StatusResponse{
		Status:           e.runtimeStatus(),
		Segment:          seg,
		Dream:            dream,
		ActiveAgreements: len(ags),
		ActiveCognitions: len(cogs),
		ActiveReminders:  activeReminders,
	})
}

func (e *Engine) handleIPCAgentsList(w http.ResponseWriter, r *http.Request) {
	items := e.listAgents()
	if items == nil {
		items = []model.DiscoveredAgent{}
	}
	writeIPCJSON(w, http.StatusOK, items)
}

func (e *Engine) handleIPCAgreementsList(w http.ResponseWriter, r *http.Request) {
	includeAll := parseBoolQuery(r, "all")
	items, err := e.store.ListAgreements(includeAll)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if items == nil {
		items = []model.Agreement{}
	}
	writeIPCJSON(w, http.StatusOK, items)
}

func (e *Engine) handleIPCAgreementsAdd(w http.ResponseWriter, r *http.Request) {
	var req model.AgreementAddRequest
	if err := decodeIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeIPCError(w, http.StatusBadRequest, "invalid_request", "agreement text is required")
		return
	}

	// D41 provenance enforcement: source_msg_id must exist in history and belong to master.
	sourceID := strings.TrimSpace(req.SourceMsgID)
	if sourceID == "" {
		writeIPCError(w, http.StatusBadRequest, "invalid_source_msg", "source_msg_id is required")
		return
	}
	srcMsg, err := e.history.VerifyMasterMessage(sourceID)
	if err != nil {
		if errors.Is(err, storage.ErrInvalidSourceMessage) {
			writeIPCError(w, http.StatusBadRequest, "invalid_source_msg", "source_msg_id must reference an existing master message")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "history_error", err.Error())
		return
	}

	sourceQuote := strings.TrimSpace(req.SourceQuote)
	if sourceQuote == "" {
		sourceQuote = srcMsg.Text
	}

	created, err := e.store.AddAgreement(req.Text, srcMsg.ID, sourceQuote)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}

	// Broadcast to UI immediately; do NOT flag NeedsRotation for Dot's own
	// in-segment doro write (Spike 3 §5.4).
	e.emitMemoryChanged()
	writeIPCJSON(w, http.StatusCreated, created)
}

func (e *Engine) handleIPCAgreementsRemove(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := e.store.RemoveAgreement(id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "agreement not found")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitMemoryChanged()
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCCognitionsList(w http.ResponseWriter, r *http.Request) {
	includeAll := parseBoolQuery(r, "all")
	items, err := e.store.ListCognitions(includeAll)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if items == nil {
		items = []model.Cognition{}
	}
	writeIPCJSON(w, http.StatusOK, items)
}

func (e *Engine) handleIPCCognitionsHistory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	cog, found, err := e.store.GetCognition(id)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if !found {
		writeIPCError(w, http.StatusNotFound, "not_found", "cognition not found")
		return
	}
	history := cog.History
	if history == nil {
		history = []model.CognitionVersion{}
	}
	writeIPCJSON(w, http.StatusOK, history)
}

func (e *Engine) handleIPCCognitionsAdd(w http.ResponseWriter, r *http.Request) {
	var req model.CognitionAddRequest
	if err := decodeIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeIPCError(w, http.StatusBadRequest, "invalid_request", "cognition text is required")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "dot"
	}
	created, err := e.store.AddCognition(req.Text, req.Reason, source, req.Pinned)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitMemoryChanged()
	writeIPCJSON(w, http.StatusCreated, created)
}

func (e *Engine) handleIPCCognitionsUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req model.CognitionUpdateRequest
	if err := decodeIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" && req.Pinned == nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_request", "text or pinned is required")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "dot"
	}
	updated, err := e.store.UpdateCognition(id, req.Text, req.Reason, source, req.Pinned)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "cognition not found")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitMemoryChanged()
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCCognitionsRemove(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := e.store.RemoveCognition(id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "cognition not found")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitMemoryChanged()
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCHistoryRecent(w http.ResponseWriter, r *http.Request) {
	limit := parseLimitQuery(r, defaultHistoryLimit)
	msgs, err := e.history.Recent(limit)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "history_error", err.Error())
		return
	}
	if msgs == nil {
		msgs = []model.HistoryMessage{}
	}
	writeIPCJSON(w, http.StatusOK, msgs)
}

func (e *Engine) handleIPCHistorySearch(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	limit := parseLimitQuery(r, defaultHistoryLimit)
	hits, err := e.history.Search(query, limit)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "history_error", err.Error())
		return
	}
	if hits == nil {
		hits = []model.HistorySearchHit{}
	}
	writeIPCJSON(w, http.StatusOK, hits)
}

func (e *Engine) handleIPCHistoryGetByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	msg, found, err := e.history.GetByID(id)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "history_error", err.Error())
		return
	}
	if !found {
		writeIPCError(w, http.StatusNotFound, "not_found", "history message not found")
		return
	}
	writeIPCJSON(w, http.StatusOK, msg)
}

func (e *Engine) handleIPCRemindersList(w http.ResponseWriter, r *http.Request) {
	includeAll := parseBoolQuery(r, "all")
	items, err := e.store.ListReminders(includeAll)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	if items == nil {
		items = []model.Reminder{}
	}
	writeIPCJSON(w, http.StatusOK, items)
}

func (e *Engine) handleIPCRemindersAdd(w http.ResponseWriter, r *http.Request) {
	var req model.ReminderAddRequest
	if err := decodeIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeIPCError(w, http.StatusBadRequest, "invalid_request", "reminder text is required")
		return
	}

	fireAt, err := e.resolveReminderSchedule(req.FireAt, req.When, req.CronExpr)
	if err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_schedule", err.Error())
		return
	}

	created, err := e.store.AddReminder(req.Text, fireAt, req.CronExpr)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitReminderChanged(&created)
	writeIPCJSON(w, http.StatusCreated, created)
}

func (e *Engine) handleIPCRemindersPause(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := e.store.SetReminderStatus(id, model.ReminderPaused)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "reminder not found")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitReminderChanged(&updated)
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCRemindersResume(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := e.resumeReminder(id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "reminder not found")
			return
		}
		writeIPCError(w, http.StatusBadRequest, "invalid_schedule", err.Error())
		return
	}
	e.emitReminderChanged(&updated)
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCRemindersDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := e.store.SetReminderStatus(id, model.ReminderCancelled)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeIPCError(w, http.StatusNotFound, "not_found", "reminder not found")
			return
		}
		writeIPCError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	e.emitReminderChanged(&updated)
	writeIPCJSON(w, http.StatusOK, updated)
}

func (e *Engine) handleIPCBrowserAction(w http.ResponseWriter, r *http.Request) {
	var req model.BrowserActionRequest
	if err := decodeIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.Action) == "" {
		writeIPCError(w, http.StatusBadRequest, "invalid_request", "browser action is required")
		return
	}
	if e.browser == nil {
		writeIPCError(w, http.StatusServiceUnavailable, "browser_unavailable", "browser controller is not configured")
		return
	}

	resp, err := e.browser.Execute(r.Context(), req)
	e.emitStatusChanged()
	if err != nil {
		writeIPCError(w, http.StatusBadRequest, "browser_error", err.Error())
		return
	}
	writeIPCJSON(w, http.StatusOK, resp)
}

func (e *Engine) handleIPCSegmentRotate(w http.ResponseWriter, r *http.Request) {
	var req model.RotateRequest
	if err := decodeOptionalIPCJSON(r, &req); err != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	seg, err := e.RotateNow(r.Context(), req.Reason, req.Force)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "rotate_error", err.Error())
		return
	}
	writeIPCJSON(w, http.StatusOK, seg)
}

func (e *Engine) handleIPCDreamTrigger(w http.ResponseWriter, r *http.Request) {
	resp, err := e.TriggerDream(r.Context(), true)
	if err != nil {
		writeIPCError(w, http.StatusInternalServerError, "dream_error", err.Error())
		return
	}
	writeIPCJSON(w, http.StatusOK, resp)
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

func writeIPCInfoAtomic(path string, info model.LocalIPCInfo) error {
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
	defer r.Body.Close()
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

func decodeOptionalIPCJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIPCRequestBytes))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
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
	writeIPCJSON(w, status, model.IPCError{
		Code:  code,
		Error: msg,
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
