// Package ui implements Dorothy's thin native desktop interface and system tray
// on top of github.com/egoist/mygo. It communicates exclusively with Core via
// the serializable model.Command / model.Event / model.StateSnapshot boundary.
package ui

import (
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
	Minimize   func()
	Close      func()
	Resize     func(width, height int)
	Size       func() (width, height int)
	Invalidate func()
	PickImages func(onPick func([]string))
	PickFiles  func(onPick func([]string))
	PickFolder func(onPick func([]string))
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
