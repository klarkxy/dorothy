package ui

import (
	"bytes"
	"image/png"
	"testing"
)

func TestBrandIcons(t *testing.T) {
	desktop, err := png.Decode(bytes.NewReader(desktopIcon))
	if err != nil {
		t.Fatal(err)
	}
	if b := desktop.Bounds(); b.Dx() != 512 || b.Dy() != 512 {
		t.Fatalf("unexpected desktop size: %v", b)
	}
	seen := make(map[string]bool)
	for _, icon := range []*trayGlyph{trayIdle, traySleep, trayOffline, trayImportant, trayWaiting, trayWorking, trayThinking} {
		data := icon.png()
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != 32 || b.Dy() != 32 || seen[string(data)] {
			t.Fatalf("invalid or duplicate tray icon: %v", b)
		}
		seen[string(data)] = true
		ink := 0
		for y := 0; y < 32; y++ {
			for x := 0; x < 32; x++ {
				r, g, b, a := img.At(x, y).RGBA()
				if r|g|b != 0 {
					t.Fatal("template must contain black ink only")
				}
				if a > 0 {
					ink++
				}
			}
		}
		if ink == 0 || ink == 32*32 {
			t.Fatal("expected both ink and transparency")
		}
	}
}

func TestTrayIconPriority(t *testing.T) {
	var s State
	check := func(want *trayGlyph) {
		t.Helper()
		if s.trayIcon() != want {
			t.Fatal("unexpected tray state")
		}
	}
	check(trayIdle)
	s.status.Busy = true
	check(trayThinking)
	s.ActiveToolTitle = "read"
	check(trayWorking)
	s.status.WaitingReason = "waiting for model"
	check(trayWaiting)
	s.status.PendingViewReminders = 1
	check(trayImportant)
	s.coreOffline = true
	check(trayOffline)
	s.coreOffline = false
	check(trayImportant)
}
