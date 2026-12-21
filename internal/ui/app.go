package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

const (
	defaultTitle  = "Dorothy"
	defaultWidth  = 460
	defaultHeight = 780
	minWidth      = 380
	minHeight     = 560
)

// Run launches Dorothy's frameless vertical companion window and system tray loop.
// It must be called on the main goroutine (mygo.App.Run requirement).
func Run(bridge CoreBridge, opts RunOptions) error {
	if opts.Title == "" {
		opts.Title = defaultTitle
	}
	if opts.Width <= 0 {
		opts.Width = defaultWidth
	}
	if opts.Height <= 0 {
		opts.Height = defaultHeight
	}

	app := mygo.App
	app.SetName(opts.Title)
	if opts.DataDir != "" {
		userDataDir := filepath.Join(opts.DataDir, "mygo-userdata")
		if err := os.MkdirAll(userDataDir, 0o755); err != nil {
			return fmt.Errorf("create mygo user data dir: %w", err)
		}
		app.SetPath(mygo.PathUserData, userDataDir)
	}

	// Subscribe before hydrating. Events that arrive while constructing
	// the native window are buffered and deduplicated by the snapshot cursor.
	var evCh <-chan model.Event
	if bridge != nil {
		var unsubscribe func()
		evCh, unsubscribe = bridge.Subscribe()
		defer unsubscribe()
	}
	st := NewState(bridge)
	registerDorothyAppProtocol()
	registerMyGoSystemAppRPC(st)
	registerMyGoKanbanRPC(st)
	registerMyGoDeepViewRPC(st)
	var quitting atomic.Bool
	var trayActive atomic.Bool

	app.OnWindowAllClosed(func() {
		if !trayActive.Load() {
			app.Quit()
		}
	})
	app.OnBeforeQuit(func(*mygo.QuitEvent) {
		quitting.Store(true)
	})

	app.WhenReady(func() {
		iconPNG := generateTrayIconPNG()

		win := mygo.NewWindow(mygo.WindowOptions{
			Title:             opts.Title,
			Width:             opts.Width,
			Height:            opts.Height,
			MinWidth:          minWidth,
			MinHeight:         minHeight,
			TitleBarStyle:     mygo.TitleBarHidden,
			HideWindowButtons: true,
			BackgroundColor:   "light-dark(#FAF7F4, #161317)",
			Content:           ui.View(st.Render),
		})
		_ = win.SetIcon(iconPNG)

		pickAsync := func(openOpts mygo.OpenDialogOptions, onPick func([]string)) {
			if onPick == nil {
				return
			}
			openOpts.Parent = win
			go func() {
				paths, err := mygo.Dialog.Open(openOpts)
				if err != nil || len(paths) == 0 {
					return
				}
				onPick(paths)
				win.Invalidate()
			}()
		}

		st.SetWindowControls(&WindowControls{
			Minimize:       win.Minimize,
			ToggleMaximize: win.ToggleMaximize,
			Close:          win.Close,
			Resize:         win.SetSize,
			Size:           win.Size,
			Invalidate:     win.Invalidate,
			Update:         win.Update,
			PickImages: func(onPick func([]string)) {
				pickAsync(mygo.OpenDialogOptions{
					Title:    "选择图片",
					Multiple: true,
					Filters: []mygo.FileFilter{
						{
							Name:       "图片文件",
							Extensions: []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "svg"},
						},
					},
				}, onPick)
			},
			PickFiles: func(onPick func([]string)) {
				pickAsync(mygo.OpenDialogOptions{
					Title:    "选择文件",
					Multiple: true,
				}, onPick)
			},
			PickFolder: func(onPick func([]string)) {
				pickAsync(mygo.OpenDialogOptions{
					Title:     "选择文件夹",
					Directory: true,
					Multiple:  true,
				}, onPick)
			},
		})
		if opts.WebViewBackend != nil {
			st.SetWebViewBackend(opts.WebViewBackend)
		} else {
			st.SetWebViewBackend(NewMyGoWebViewBackend(win, opts.DisableWebView))
		}
		st.Sidebar().SetInvalidateHook(win.Invalidate)

		trayMenu := mygo.NewMenu([]*mygo.MenuItem{
			{
				Label: "打开桃乐丝",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					win.Show()
					win.Focus()
				},
			},
			mygo.Separator(),
			{
				Label: "退出桃乐丝",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					quitting.Store(true)
					app.Quit()
				},
			},
		})

		tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "dorothy-tray",
			Icon:    iconPNG,
			ToolTip: opts.Title,
			Menu:    trayMenu,
		})
		if err != nil {
			if errors.Is(err, errors.ErrUnsupported) {
				log.Printf("ui: system tray unsupported on this platform; keeping standard window behavior")
			} else {
				log.Printf("ui: create system tray failed: %v", err)
			}
		} else {
			trayActive.Store(true)
			tray.OnClick(func() {
				win.Show()
				win.Focus()
			})
		}

		win.OnClose(func(e *mygo.CloseEvent) {
			if trayActive.Load() && !quitting.Load() {
				e.PreventDefault()
				win.Hide()
			}
		})

		var stopOnce sync.Once
		done := make(chan struct{})

		if bridge != nil {
			go func() {
				for {
					select {
					case <-done:
						return
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						if st.ApplyEvent(ev) {
							snap, err := FreshSnapshot(context.Background(), bridge)
							if err == nil {
								st.ApplyEvent(model.Event{Kind: model.EventSnapshot, InstanceID: snap.InstanceID, Seq: snap.LastEventSeq, Snapshot: &snap})
							} else {
								st.ApplyEvent(model.Event{Kind: model.EventError, Error: "core_offline: snapshot unavailable"})
							}
						}
						if ev.Kind == model.EventReminderNotification && ev.Reminder != nil {
							if tray != nil {
								tray.SetToolTip(fmt.Sprintf("%s · 提醒：%s", opts.Title, ev.Reminder.Text))
							}
							if st.SystemNotificationsEnabled() {
								showReminderNotification(opts.Title, ev.Reminder, win)
							}
						}
						win.Invalidate()
					}
				}
			}()
		}

		app.OnQuit(func() {
			stopOnce.Do(func() {
				close(done)
				st.Shutdown()
				if tray != nil {
					tray.Destroy()
				}
			})
		})

		win.Invalidate()

		if opts.SmokeScript != nil {
			go opts.SmokeScript(app, win, st)
		}
	})

	return app.Run()
}

var (
	myGoSystemRPCOnce sync.Once
	myGoSystemRPCMu   sync.RWMutex
	myGoSystemRPCHost *State
)

type myGoSystemAppRPC struct{}

// Dispatch is the single narrowly scoped Go RPC bound via mygo.BindAs("dorothySystem", ...)
// for built-in system WebView App pages. It verifies that mygo.CallerPage(ctx) matches
// the exact mounted built-in system WebView for the claimed view_id before forwarding
// to SystemAppHost.HandleWebViewMessage (D86, V2-44).
func (myGoSystemAppRPC) Dispatch(ctx context.Context, rawJSON string) (string, error) {
	myGoSystemRPCMu.RLock()
	st := myGoSystemRPCHost
	myGoSystemRPCMu.RUnlock()
	if st == nil {
		return "", ErrViewChannelRevoked
	}
	var probe struct {
		ViewID string `json:"view_id"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &probe); err != nil || probe.ViewID == "" {
		return "", ErrViewChannelRevoked
	}
	callerPage := mygo.CallerPage(ctx)
	if !st.Sidebar().VerifyNativePageForView(probe.ViewID, callerPage) {
		return "", ErrSystemAppOnly
	}
	return st.SystemApps().HandleWebViewMessage(ctx, rawJSON)
}

func registerMyGoSystemAppRPC(st *State) {
	myGoSystemRPCMu.Lock()
	myGoSystemRPCHost = st
	myGoSystemRPCMu.Unlock()
	myGoSystemRPCOnce.Do(func() {
		mygo.BindAs("dorothySystem", myGoSystemAppRPC{})
	})
}

func showReminderNotification(appTitle string, rem *model.Reminder, win *mygo.Window) {
	if rem == nil {
		return
	}
	title := "桃乐丝 · 提醒"
	if appTitle != "" && appTitle != defaultTitle {
		title = appTitle + " · 提醒"
	}
	notif := mygo.NewNotification(mygo.NotificationOptions{
		ID:    "dorothy-reminder-" + rem.ID,
		Title: title,
		Body:  rem.Text,
	})
	if win != nil {
		notif.OnClick(func() {
			win.Show()
			win.Focus()
		})
	}
	if err := notif.Show(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		log.Printf("ui: show notification failed: %v", err)
	}
}

// RenderViewPNG renders a single frame of Dorothy's vertical companion UI
// (with optional modal overlay sheet open) to a PNG file via mygo's ui.Render.
func RenderViewPNG(snap model.StateSnapshot, view OverlayKind, width, height int, outPath string) error {
	if width <= 0 {
		width = defaultWidth
	}
	if height <= 0 {
		height = defaultHeight
	}
	if outPath == "" {
		return errors.New("outPath is required")
	}

	st := NewStateFromSnapshot(snap, view)
	defer st.Shutdown()
	img := ui.Render(st.Render, width, height, 1)

	if dir := filepath.Dir(outPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory %q: %w", dir, err)
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return fmt.Errorf("encode PNG: %w", err)
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write PNG %q: %w", outPath, err)
	}
	return nil
}

// generateTrayIconPNG creates a crisp 64x64 PNG tray & window icon featuring
// Dorothy's (桃乐丝) pink whale avatar over a warm ivory badge so it stays
// legible on both dark and light taskbars.
func generateTrayIconPNG() []byte {
	const size = 64
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	bgFill := color.NRGBA{R: 250, G: 247, B: 244, A: 255} // #FAF7F4
	cx, cy := float64(size-1)/2.0, float64(size-1)/2.0
	outerR := float64(size)/2.0 - 0.5

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dist := math.Hypot(float64(x)-cx, float64(y)-cy)
			if dist <= outerR+0.5 {
				c := bgFill
				if dist > outerR-0.5 {
					alpha := math.Max(0, math.Min(1, outerR+0.5-dist))
					c.A = uint8(math.Round(alpha * 255))
				}
				img.SetNRGBA(x, y, c)
			}
		}
	}

	if whale := iconDotAvatar.Image(size, size, nil); whale != nil {
		draw.Draw(img, img.Bounds(), whale, image.Point{}, draw.Over)
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

var (
	kanbanRPCBindOnce sync.Once
	kanbanRPCMu       sync.RWMutex
	kanbanRPCState    *State
)

type myGoKanbanRPC struct{}

func (myGoKanbanRPC) Dispatch(ctx context.Context, rawJSON string) (string, error) {
	kanbanRPCMu.RLock()
	st := kanbanRPCState
	kanbanRPCMu.RUnlock()
	if st == nil {
		return "", ErrKanbanViewNotOpen
	}
	kb := st.Kanban()
	if kb == nil {
		return "", ErrKanbanViewNotOpen
	}
	return kb.HandleNativeWebViewMessage(ctx, rawJSON, mygo.CallerPage(ctx))
}

func registerMyGoKanbanRPC(st *State) {
	kanbanRPCMu.Lock()
	kanbanRPCState = st
	kanbanRPCMu.Unlock()
	kanbanRPCBindOnce.Do(func() {
		mygo.BindAs("dorothyKanban", myGoKanbanRPC{})
	})
}

var (
	deepViewRPCBindOnce sync.Once
	deepViewRPCMu       sync.RWMutex
	deepViewRPCState    *State
)

type myGoDeepViewRPC struct{}

// Dispatch is the narrowly scoped Go RPC bound via mygo.BindAs("dorothyDeepView", ...)
// strictly for GV-03 expanded DeepUI side WebView views. It verifies that
// mygo.CallerPage(ctx) matches the exact mounted deepui:* WebView before
// forwarding to DeepViewSideAppHost.HandleMessage (GV-03-2).
func (myGoDeepViewRPC) Dispatch(ctx context.Context, rawJSON string) (string, error) {
	deepViewRPCMu.RLock()
	st := deepViewRPCState
	deepViewRPCMu.RUnlock()
	if st == nil {
		return "", ErrViewChannelRevoked
	}
	if len(rawJSON) > maxDeepViewMessageBytes {
		return "", ErrDeepViewMessageTooLarge
	}
	var probe struct {
		ViewID string `json:"view_id"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &probe); err != nil || probe.ViewID == "" {
		return "", ErrViewChannelRevoked
	}
	if !st.Sidebar().VerifyNativeDeepViewPage(probe.ViewID, mygo.CallerPage(ctx)) {
		return "", ErrDeepViewActionForbidden
	}
	return st.DeepViewSide().HandleMessage(ctx, rawJSON)
}

func registerMyGoDeepViewRPC(st *State) {
	deepViewRPCMu.Lock()
	deepViewRPCState = st
	deepViewRPCMu.Unlock()
	deepViewRPCBindOnce.Do(func() {
		mygo.BindAs("dorothyDeepView", myGoDeepViewRPC{})
	})
}
