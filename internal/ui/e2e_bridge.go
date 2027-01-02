//go:build e2e

package ui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

const (
	defaultE2EBridgeOpTimeout = 15 * time.Second
	maxE2EBridgeOpTimeout     = 60 * time.Second
)

type e2eBridgeRequest struct {
	ID        any    `json:"id,omitempty"`
	Method    string `json:"method"`
	ViewID    string `json:"view_id,omitempty"`
	AppID     string `json:"app_id,omitempty"`
	Script    string `json:"script,omitempty"`
	Path      string `json:"path,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
	AllowQuit bool   `json:"allow_quit,omitempty"`
}

type e2eBridgeResponse struct {
	ID     any    `json:"id,omitempty"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// startE2EBridge starts a local Unix-socket diagnostic bridge for -tags e2e builds
// when DOROTHY_E2E_BRIDGE is set. It bridges embedded WebView2 Eval/CapturePage and
// window lifecycle queries that mygo/plugins/automation does not cover directly.
func startE2EBridge(app *mygo.Application, win *mygo.Window, st *State, quitting, trayActive *atomic.Bool) func() {
	sockPath := strings.TrimSpace(os.Getenv("DOROTHY_E2E_BRIDGE"))
	if sockPath == "" {
		return func() {}
	}
	if dir := filepath.Dir(sockPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		log.Printf("ui: e2e bridge listen %q failed: %v", sockPath, err)
		return func() {}
	}

	var (
		closeOnce sync.Once
		stopped   atomic.Bool
		stopCh    = make(chan struct{})
		connMu    sync.Mutex
		conns     = make(map[net.Conn]struct{})
	)
	stop := func() {
		closeOnce.Do(func() {
			stopped.Store(true)
			close(stopCh)
			_ = ln.Close()
			connMu.Lock()
			for c := range conns {
				_ = c.Close()
			}
			connMu.Unlock()
			_ = os.Remove(sockPath)
		})
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if stopped.Load() {
				_ = conn.Close()
				return
			}
			connMu.Lock()
			if stopped.Load() {
				connMu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			connMu.Unlock()
			go func(c net.Conn) {
				defer func() {
					connMu.Lock()
					delete(conns, c)
					connMu.Unlock()
				}()
				handleE2EBridgeConn(c, app, win, st, quitting, trayActive, &stopped, stopCh)
			}(conn)
		}
	}()

	return stop
}

func e2eOpTimeout(timeoutMS int) time.Duration {
	if timeoutMS <= 0 {
		return defaultE2EBridgeOpTimeout
	}
	d := time.Duration(timeoutMS) * time.Millisecond
	if d > maxE2EBridgeOpTimeout {
		return maxE2EBridgeOpTimeout
	}
	return d
}

func runE2EWithTimeout[T any](timeout time.Duration, stopCh <-chan struct{}, fn func() (T, error)) (T, error) {
	type opResult struct {
		val T
		err error
	}
	ch := make(chan opResult, 1)
	go func() {
		val, err := fn()
		ch <- opResult{val: val, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var zero T
	select {
	case res := <-ch:
		return res.val, res.err
	case <-stopCh:
		return zero, errors.New("e2e bridge shutting down")
	case <-timer.C:
		return zero, fmt.Errorf("e2e operation timed out after %s", timeout)
	}
}

func handleE2EBridgeConn(conn net.Conn, app *mygo.Application, win *mygo.Window, st *State, quitting, trayActive, stopped *atomic.Bool, stopCh <-chan struct{}) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	enc := json.NewEncoder(conn)
	enc.SetEscapeHTML(false)

	for sc.Scan() {
		if stopped.Load() || (quitting != nil && quitting.Load()) {
			_ = enc.Encode(e2eBridgeResponse{Error: "e2e bridge shutting down"})
			return
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req e2eBridgeRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(e2eBridgeResponse{Error: fmt.Sprintf("invalid json: %v", err)})
			continue
		}
		if req.Method == "quit" {
			if quitting != nil {
				quitting.Store(true)
			}
			_ = enc.Encode(e2eBridgeResponse{ID: req.ID, Result: map[string]any{"ok": true}})
			go mygo.RunOnMain(func() {
				app.Quit()
			})
			return
		}
		res, err := dispatchE2EBridge(req, app, win, st, quitting, trayActive, stopped, stopCh)
		resp := e2eBridgeResponse{ID: req.ID, Result: res}
		if err != nil {
			resp.Error = err.Error()
		}
		if enc.Encode(resp) != nil {
			return
		}
	}
}

func dispatchE2EBridge(req e2eBridgeRequest, app *mygo.Application, win *mygo.Window, st *State, quitting, trayActive, stopped *atomic.Bool, stopCh <-chan struct{}) (any, error) {
	if stopped.Load() || (quitting != nil && quitting.Load()) {
		return nil, errors.New("e2e bridge shutting down")
	}
	switch req.Method {
	case "state":
		var bounds mygo.Rectangle
		var visible, focused, destroyed bool
		var w, h int
		mygo.RunOnMain(func() {
			destroyed = win.IsDestroyed()
			if !destroyed {
				visible = win.IsVisible()
				focused = win.IsFocused()
				bounds = win.Bounds()
				w, h = win.Size()
			}
		})
		sideSnap := st.Sidebar().Snapshot()
		openTabs := make([]map[string]any, 0, len(sideSnap.OpenTabs))
		for _, tab := range sideSnap.OpenTabs {
			openTabs = append(openTabs, map[string]any{
				"app_id":            tab.AppID,
				"view_id":           tab.ViewID,
				"title":             tab.Title,
				"status":            tab.Status,
				"url":               tab.CurrentURL,
				"origin":            tab.Origin,
				"nav_epoch":         tab.NavEpoch,
				"degraded_reason":   tab.DegradedReason,
				"last_error":        tab.LastError,
				"pinned":            tab.Pinned,
				"generated_view_id": tab.GeneratedViewID,
				"snapshot_id":       tab.SnapshotID,
			})
		}
		st.mu.Lock()
		msgCount := len(st.messages)
		lastMsg := ""
		lastSpeaker := ""
		if msgCount > 0 {
			lastMsg = st.messages[msgCount-1].Text
			lastSpeaker = string(st.messages[msgCount-1].Speaker)
		}
		out := map[string]any{
			"window": map[string]any{
				"visible":   visible,
				"focused":   focused,
				"destroyed": destroyed,
				"width":     w,
				"height":    h,
				"bounds":    bounds,
			},
			"tray_active":       trayActive != nil && trayActive.Load(),
			"webview_available": mygo.WebViewAvailable(),
			"theme":             st.config.Theme,
			"harness_kind":      st.config.Harness.Kind,
			"harness_model":     st.config.Harness.Model,
			"agent_connected":   st.status.AgentConnected,
			"busy":              st.status.Busy,
			"waiting_reason":    st.status.WaitingReason,
			"streaming_active":  st.streamingActive,
			"streaming_text":    st.StreamingText,
			"streaming_thought": st.StreamingThought,
			"active_tool_title": st.ActiveToolTitle,
			"chat_draft":        st.chatInput,
			"attachments_count": len(st.attachments),
			"core_offline":      st.coreOffline,
			"error_banner":      st.errorBanner,
			"composer_error":    st.composerError,
			"active_overlay":    st.activeOverlay,
			"messages_count":    msgCount,
			"last_speaker":      lastSpeaker,
			"last_message":      lastMsg,
			"reminders_count":   len(st.reminders),
			"tasks_count":       len(st.tasks),
			"sidebar": map[string]any{
				"active_app_id":       sideSnap.ActiveAppID,
				"narrow_showing_side": sideSnap.NarrowShowingSide,
				"drawer_open":         sideSnap.DrawerOpen,
				"catalog_collapsed":   sideSnap.CatalogCollapsed,
				"backend_name":        sideSnap.BackendName,
				"backend_available":   sideSnap.BackendAvailable,
				"open_tabs":           openTabs,
			},
		}
		st.mu.Unlock()
		return out, nil

	case "eval":
		viewID, err := resolveE2EViewID(st, req.ViewID, req.AppID)
		if err != nil {
			return nil, err
		}
		val, err := runE2EWithTimeout(e2eOpTimeout(req.TimeoutMS), stopCh, func() (any, error) {
			return st.Sidebar().EvalView(viewID, 0, "", req.Script)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"view_id": viewID, "value": val}, nil

	case "capture_webview":
		viewID, err := resolveE2EViewID(st, req.ViewID, req.AppID)
		if err != nil {
			return nil, err
		}
		data, err := runE2EWithTimeout(e2eOpTimeout(req.TimeoutMS), stopCh, func() ([]byte, error) {
			return captureE2EView(st.Sidebar(), viewID)
		})
		if err != nil {
			return nil, err
		}
		width, height := 0, 0
		if cfg, err := png.DecodeConfig(bytes.NewReader(data)); err == nil {
			width, height = cfg.Width, cfg.Height
		}
		if req.Path != "" {
			if dir := filepath.Dir(req.Path); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return nil, err
				}
			}
			if err := os.WriteFile(req.Path, data, 0o644); err != nil {
				return nil, err
			}
		}
		return map[string]any{
			"view_id": viewID,
			"path":    req.Path,
			"bytes":   len(data),
			"width":   width,
			"height":  height,
		}, nil

	case "resize":
		if req.Width <= 0 || req.Height <= 0 {
			return nil, errors.New("width and height must be positive")
		}
		var actualW, actualH int
		mygo.RunOnMain(func() {
			if !win.IsDestroyed() {
				win.SetSize(req.Width, req.Height)
				win.Invalidate()
				actualW, actualH = win.Size()
			}
		})
		return map[string]any{"width": actualW, "height": actualH}, nil

	case "close_window":
		tray := trayActive != nil && trayActive.Load()
		var visible, destroyed bool
		if !tray && !req.AllowQuit {
			// Without an active tray, win.Close() would quit the entire process;
			// hide the window instead unless allow_quit is explicitly requested.
			mygo.RunOnMain(func() {
				if !win.IsDestroyed() {
					win.Hide()
					visible = win.IsVisible()
					destroyed = win.IsDestroyed()
				}
			})
			return map[string]any{
				"ok":          true,
				"action":      "hidden",
				"tray_active": false,
				"visible":     visible,
				"destroyed":   destroyed,
			}, nil
		}
		mygo.RunOnMain(func() {
			if !win.IsDestroyed() {
				win.Close()
				destroyed = win.IsDestroyed()
				if !destroyed {
					visible = win.IsVisible()
				}
			}
		})
		action := "hidden"
		if destroyed || !tray {
			action = "closed"
		}
		return map[string]any{
			"ok":          true,
			"action":      action,
			"tray_active": tray,
			"visible":     visible,
			"destroyed":   destroyed,
		}, nil

	case "show_window":
		mygo.RunOnMain(func() {
			if !win.IsDestroyed() {
				win.Show()
				win.Invalidate()
			}
		})
		return map[string]any{"ok": true}, nil

	case "quit":
		if quitting != nil {
			quitting.Store(true)
		}
		mygo.RunOnMain(func() {
			app.Quit()
		})
		return map[string]any{"ok": true}, nil

	default:
		return nil, fmt.Errorf("unknown e2e method %q", req.Method)
	}
}

func resolveE2EViewID(st *State, viewID, appID string) (string, error) {
	if vid := strings.TrimSpace(viewID); vid != "" {
		return vid, nil
	}
	snap := st.Sidebar().Snapshot()
	targetApp := strings.TrimSpace(appID)
	if targetApp == "" {
		targetApp = snap.ActiveAppID
	}
	if targetApp == "" {
		return "", errors.New("no active side app panel")
	}
	for _, p := range snap.OpenTabs {
		if p.AppID == targetApp && p.ViewID != "" {
			return p.ViewID, nil
		}
	}
	return "", fmt.Errorf("no mounted view for app %q", targetApp)
}

func captureE2EView(m *SidebarManager, viewID string) ([]byte, error) {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(strings.TrimSpace(viewID))
	if panel == nil || panel.Binding.Revoked || panel.Status == ViewStatusDegraded || panel.Status == ViewStatusClosed {
		m.mu.Unlock()
		return nil, ErrViewChannelRevoked
	}
	inst := panel.instance
	m.mu.Unlock()
	if inst == nil || inst.IsDestroyed() {
		return nil, ErrViewChannelRevoked
	}
	return inst.CapturePage()
}
