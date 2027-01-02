package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	bbolterrors "go.etcd.io/bbolt/errors"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// LocalOptions configures a process that owns one local data directory.
// PrepareConfig, if supplied, runs only after the database lock is acquired.
type LocalOptions struct {
	DataDir       string
	DorothyBinDir string
	Standalone    bool
	OwnerToken    string // out-of-band, must never go into Core discovery
	PrepareConfig func() (model.AppConfig, error)
	Now           func() time.Time
	NewACPClient  func() acpclient.SessionRunner
}

// StartLocal acquires the same lifetime database lock used by Engine.Start
// before writing config, workspace files or IPC discovery information. The
// descriptor is discovery, never proof of ownership (it can be stale).
func StartLocal(ctx context.Context, opts LocalOptions) (*Engine, model.AppConfig, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, model.AppConfig{}, errors.New("core: data directory is required")
	}
	if (opts.Standalone && len(opts.OwnerToken) != 2*ipcTokenBytes) ||
		(!opts.Standalone && opts.OwnerToken != "") {
		return nil, model.AppConfig{}, errors.New("core: standalone mode requires a dedicated owner credential")
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, model.AppConfig{}, fmt.Errorf("core: resolve data directory: %w", err)
	}
	store, err := storage.Open(filepath.Join(dataDir, "dorothy.db"))
	if err != nil {
		if errors.Is(err, bbolterrors.ErrTimeout) {
			err = fmt.Errorf("data directory in use; use dorothy status to check the existing Core: %w", err)
		}
		return nil, model.AppConfig{}, err
	}
	release := true
	defer func() {
		if release {
			_ = store.Close()
		}
	}()
	path := filepath.Join(dataDir, "config.json")
	var cfg model.AppConfig
	if opts.PrepareConfig != nil {
		cfg, err = opts.PrepareConfig()
	} else {
		cfg, err = loadLocalConfig(dataDir, path)
	}
	if err != nil {
		return nil, model.AppConfig{}, err
	}
	cfg.DataDir = dataDir
	engine, err := NewEngine(EngineOptions{
		Config:        cfg,
		ConfigPath:    path,
		DorothyBinDir: opts.DorothyBinDir,
		Now:           opts.Now,
		NewACPClient:  opts.NewACPClient,
	})
	if err != nil {
		return nil, model.AppConfig{}, err
	}
	engine.standalone = opts.Standalone
	engine.ownerToken = opts.OwnerToken
	release = false // start owns the lock from this point
	if err := engine.startLifeLoop(ctx, store); err != nil {
		return nil, model.AppConfig{}, err
	}
	return engine, engine.getConfig(), nil
}

func loadLocalConfig(dir, path string) (model.AppConfig, error) {
	cfg, err := model.LoadConfig(path)
	if err != nil {
		return model.AppConfig{}, err
	}
	cfg.DataDir = dir
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := model.SaveConfig(path, cfg); err != nil {
			return model.AppConfig{}, err
		}
	} else if err != nil {
		return model.AppConfig{}, err
	}
	return cfg, nil
}

// Done closes when the standalone service has been asked to stop.
func (e *Engine) Done() <-chan struct{} { return e.runCtx.Done() }

// ErrStandaloneInference marks operations that would run a model in the
// local owner-only service before runtime authorization ships in P2-03.
var ErrStandaloneInference = errors.New("core: model execution is disabled in dorothy serve")

func (e *Engine) registerLocalRoutes(mux *http.ServeMux, ownerToken string) {
	owner := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !authorizeBearer(r.Header.Get("Authorization"), ownerToken) {
				writeIPCError(w, http.StatusUnauthorized, "unauthorized", "owner credential required")
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /v1/local/settings", owner(func(w http.ResponseWriter, r *http.Request) {
		resp, execErr := e.ExecuteAction(r.Context(), model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_cli"}, model.ActionInvokeRequest{
			Action: model.ActionConfigGet,
		})
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, resp.Data)
	}))
	mux.HandleFunc("POST /v1/local/messages", owner(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			// Addressed is an authenticated, asynchronously delivered owner request.
			// It can narrow scheduling privileges but cannot grant owner identity.
			Addressed   bool             `json:"addressed,omitempty"`
			TaskID      string           `json:"task_id,omitempty"`
			OwnerSpan   *model.OwnerSpan `json:"owner_span,omitempty"`
			Text        string           `json:"text"`
			ClientID    string           `json:"client_id,omitempty"`
			RequestID   string           `json:"request_id,omitempty"`
			BranchRef   string           `json:"branch_ref,omitempty"`
			WorkspaceID string           `json:"workspace_id,omitempty"`
		}
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		if strings.TrimSpace(req.Text) == "" {
			writeIPCError(w, http.StatusBadRequest, "empty_message", "message text is required")
			return
		}
		if req.ClientID == "" {
			req.ClientID = strings.TrimSpace(r.Header.Get("X-Dorothy-Client-ID"))
		}
		if req.RequestID == "" {
			req.RequestID = strings.TrimSpace(r.Header.Get("X-Dorothy-Request-ID"))
		}
		if req.WorkspaceID == "" {
			req.WorkspaceID = strings.TrimSpace(r.Header.Get("X-Dorothy-Workspace"))
		}
		if err := e.Send(model.Command{
			Kind:   model.CmdSendMessage,
			TaskID: req.TaskID, Addressed: req.Addressed, OwnerSpan: req.OwnerSpan,
			Text:        req.Text,
			ClientID:    req.ClientID,
			RequestID:   req.RequestID,
			BranchRef:   req.BranchRef,
			WorkspaceID: req.WorkspaceID,
		}); err != nil {
			var execErr *ActionExecError
			if errors.As(err, &execErr) {
				writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
				return
			}
			writeIPCError(w, http.StatusInternalServerError, "send_failed", err.Error())
			return
		}
		writeIPCJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	}))
	mux.HandleFunc("POST /v1/local/stop", owner(func(w http.ResponseWriter, r *http.Request) {
		writeIPCJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
		e.runCancel()
	}))
}
