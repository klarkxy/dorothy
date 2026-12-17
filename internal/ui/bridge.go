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

// Tab identifies one of the four primary navigation destinations in Dorothy.
type Tab string

const (
	TabChat      Tab = "chat"
	TabMemory    Tab = "memory"
	TabReminders Tab = "reminders"
	TabSettings  Tab = "settings"
)

// RunOptions configures the desktop application window, data isolation, and
// optional automated verification hooks.
type RunOptions struct {
	DataDir     string
	Title       string
	Width       int
	Height      int
	SmokeScript func(app *mygo.Application, win *mygo.Window, st *State)
}
