// Package ui implements Dorothy's thin native desktop interface and system tray
// on top of github.com/egoist/mygo. It communicates exclusively with Core via
// the serializable model.Command / model.Event / model.StateSnapshot boundary.
package ui

import (
	"context"
	"time"

	"github.com/egoist/mygo"

	"dorothy/internal/model"
)

// CoreBridge is the narrow serializable boundary between the thin UI layer and
// Dorothy Core (D32). It is implicitly satisfied by internal/core.Engine.
type CoreBridge interface {
	Send(cmd model.Command) error
	Subscribe() (<-chan model.Event, func())
	Snapshot() model.StateSnapshot
}

// FreshSnapshot is for gap recovery and explicit reads. A stale offline
// cache cannot satisfy either, even when it is useful for initial rendering.
func FreshSnapshot(ctx context.Context, bridge CoreBridge) (model.StateSnapshot, error) {
	if remote, ok := bridge.(*RemoteBridge); ok {
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return remote.fetchSnapshot(readCtx)
	}
	return bridge.Snapshot(), nil
}

// ActionBridge is an optional extension of CoreBridge satisfied by both
// *core.Engine (in-process) and *ui.RemoteBridge (over localhost HTTP IPC).
// Built-in system WebView Apps submit managed operations through this shared
// business gateway so Settings, Memory, Schedule, and Board share identical
// validation, persistence, event emission, and source attribution with CLI,
// conversation tools, Batch, PTC, and reflex rules (D81, D102, V2-15, V2-42, V2-72).
type ActionBridge interface {
	InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error)
}

// SystemViewGrantBridge is an optional extension of CoreBridge satisfied by
// *core.Engine to mint and revoke Core-side CallerAppView capability grants
// bound to each open system WebView App instance (D86, D134).
type SystemViewGrantBridge interface {
	IssueSystemViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (model.CallerIdentity, string, error)
	RevokeSystemViewGrant(token string)
}

// ProtectedSecretBridge is an optional extension of CoreBridge satisfied by
// *core.Engine for protected credential input in Settings / native recovery
// without ever emitting secrets into events, snapshots, history, or chat (V2-43).
type ProtectedSecretBridge interface {
	SetProtectedSecret(key, value string) (model.ConfigView, error)
}

// GeneratedViewRefreshBridge is an optional extension of CoreBridge satisfied by
// *core.Engine so trusted host chrome (never untrusted WebView or model content)
// can trigger model-free temporary-reflex refreshes for bound GeneratedViews (GV-06).
type GeneratedViewRefreshBridge interface {
	RefreshGeneratedViewBridge(ctx context.Context, caller model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error)
}

// Tab identifies the active view or modal overlay sheet in Dorothy.
// TabChat represents the uncluttered vertical conversation canvas with no sheet open.
type Tab string

// OverlayKind is an alias for Tab identifying which modal overlay sheet is open.
type OverlayKind = Tab

const (
	TabChat      Tab = "chat"
	TabMemory    Tab = "memory"
	TabReminders Tab = "reminders"
	TabSettings  Tab = "settings"
	TabAgents    Tab = "agents"

	OverlayNone        OverlayKind = TabChat
	OverlayMemory      OverlayKind = TabMemory
	OverlayReminders   OverlayKind = TabReminders
	OverlaySettings    OverlayKind = TabSettings
	OverlayAgentPicker OverlayKind = TabAgents
)

// WindowControls binds the frameless header's minimal window buttons, native
// OS path pickers, and responsive side-pane resize hooks to the host window.
type WindowControls struct {
	Minimize       func()
	ToggleMaximize func()
	Close          func()
	Resize         func(width, height int)
	Size           func() (width, height int)
	Invalidate     func()
	Update         func(func())
	PickImages     func(onPick func([]string))
	PickFiles      func(onPick func([]string))
	PickFolder     func(onPick func([]string))
}

// RunOptions configures the desktop application window, data isolation,
// WebView host adapter, and optional automated verification hooks.
type RunOptions struct {
	DataDir        string
	Title          string
	Width          int
	Height         int
	WebViewBackend WebViewBackend
	DisableWebView bool
	SmokeScript    func(app *mygo.Application, win *mygo.Window, st *State)
}
