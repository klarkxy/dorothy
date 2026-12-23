package ui

import (
	"bytes"
	_ "embed"
	"image/png"
	"sync"
)

//go:embed icons/desktop.png
var desktopIcon []byte

// Each template is drawn once at 2x. MyGo handles the taskbar/menu bar tint.
type trayGlyph struct {
	png func() []byte
}

func newTrayGlyph(name string) *trayGlyph {
	return &trayGlyph{png: sync.OnceValue(func() []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, mustIcon("tray-"+name).Image(32, 32, nil)); err != nil {
			panic(err)
		}
		return buf.Bytes()
	})}
}

var (
	trayIdle      = newTrayGlyph("idle")
	traySleep     = newTrayGlyph("sleep")
	trayOffline   = newTrayGlyph("offline")
	trayImportant = newTrayGlyph("important")
	trayWaiting   = newTrayGlyph("waiting")
	trayWorking   = newTrayGlyph("working")
	trayThinking  = newTrayGlyph("thinking")
)

func (s *State) trayIcon() *trayGlyph {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.coreOffline:
		return trayOffline
	case s.status.PendingViewReminders > 0:
		return trayImportant
	case s.status.WaitingReason != "":
		return trayWaiting
	case s.ActiveToolTitle != "":
		return trayWorking
	case s.status.Busy || s.status.AgentStarting || s.streamingActive:
		return trayThinking
	default:
		return trayIdle
	}
}
