package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.etcd.io/bbolt"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// LocalOptions configures a process that owns one local data directory.
// PrepareConfig, if supplied, runs only after the database lock is acquired.
type LocalOptions struct {
	DataDir       string
	DoroBinDir    string
	Standalone    bool
	PrepareConfig func() (model.AppConfig, error)
}

// StartLocal acquires the same lifetime database lock used by Engine.Start
// before writing config, workspace files or IPC discovery information. The
// descriptor is discovery, never proof of ownership (it can be stale).
func StartLocal(ctx context.Context, opts LocalOptions) (*Engine, model.AppConfig, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, model.AppConfig{}, errors.New("core: data directory is required")
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, model.AppConfig{}, fmt.Errorf("core: resolve data directory: %w", err)
	}
	store, err := storage.Open(filepath.Join(dataDir, "dorothy.db"))
	if err != nil {
		if errors.Is(err, bbolt.ErrTimeout) {
			err = fmt.Errorf("data directory in use; use doro status to check the existing Core: %w", err)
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
	engine, err := NewEngine(EngineOptions{Config: cfg, ConfigPath: path, DoroBinDir: opts.DoroBinDir})
	if err != nil {
		return nil, model.AppConfig{}, err
	}
	engine.standalone = opts.Standalone
	release = false // start owns the lock from this point
	if err := engine.start(ctx, store); err != nil {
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

func (e *Engine) localModelAvailable() bool {
	cfg := e.getConfig()
	// Loading defaults selects a harness kind even in a fresh home. Do
	// not treat discovery of that executable as permission to start it.
	if e.standalone && strings.TrimSpace(cfg.Harness.Model) == "" && len(cfg.Harness.Command) == 0 {
		return false
	}
	profile, err := acpclient.ResolveProfileWithCustom(cfg.Harness, cfg.CustomAgents)
	if err != nil {
		return false
	}
	_, _, err = acpclient.ResolveCommand(profile)
	return err == nil
}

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
		cfg := e.getConfig()
		// Don't return the full config: harness environment may contain secrets.
		writeIPCJSON(w, http.StatusOK, map[string]any{
			"harness": cfg.Harness.Kind, "model": cfg.Harness.Model,
			"effort": cfg.Harness.Effort, "model_available": e.localModelAvailable(),
			"standalone": e.standalone,
		})
	}))
	mux.HandleFunc("POST /v1/local/messages", owner(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		if strings.TrimSpace(req.Text) == "" {
			writeIPCError(w, http.StatusBadRequest, "empty_message", "message text is required")
			return
		}
		if err := e.Send(model.Command{Kind: model.CmdSendMessage, Text: req.Text}); err != nil {
			writeIPCError(w, http.StatusInternalServerError, "send_failed", err.Error())
			return
		}
		writeIPCJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	}))
	mux.HandleFunc("POST /v1/local/stop", owner(func(w http.ResponseWriter, r *http.Request) {
		if !e.standalone {
			writeIPCError(w, http.StatusConflict, "desktop_core", "stop the desktop-hosted Core from the desktop")
			return
		}
		writeIPCJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
		e.runCancel()
	}))
}
