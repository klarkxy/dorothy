package ui

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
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

	st := NewState(bridge)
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
			BackgroundColor:   "light-dark(#F6F4EF, #171614)",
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
			Minimize: win.Minimize,
			Close:    win.Close,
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

		trayMenu := mygo.NewMenu([]*mygo.MenuItem{
			{
				Label: "打开 Dorothy",
				Click: func(*mygo.MenuItem, *mygo.Window) {
					win.Show()
					win.Focus()
				},
			},
			mygo.Separator(),
			{
				Label: "退出 Dorothy",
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
		var unsub func()

		if bridge != nil {
			var evCh <-chan model.Event
			evCh, unsub = bridge.Subscribe()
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
							st.Hydrate(bridge.Snapshot())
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
				if unsub != nil {
					unsub()
				}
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

func showReminderNotification(appTitle string, rem *model.Reminder, win *mygo.Window) {
	if rem == nil {
		return
	}
	title := "Dorothy · 提醒"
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

// generateTrayIconPNG creates a crisp 32x32 PNG tray icon in memory: a calm
// charcoal circle accented with subtle warm terracotta-amber and a centered "D".
func generateTrayIconPNG() []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	bgFill := color.NRGBA{R: 27, G: 30, B: 36, A: 255}
	accent := color.NRGBA{R: 201, G: 138, B: 75, A: 255}
	cx, cy := 15.5, 15.5
	outerR := 14.5
	innerR := 12.6

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			dist := math.Hypot(dx, dy)
			if dist <= outerR+0.5 {
				var c color.NRGBA
				if dist >= innerR {
					c = accent
				} else {
					c = bgFill
				}
				if dist > outerR-0.5 {
					alpha := math.Max(0, math.Min(1, outerR+0.5-dist))
					c.A = uint8(math.Round(alpha * 255))
				}
				img.SetNRGBA(x, y, c)
			}
		}
	}

	for y := 9; y <= 22; y++ {
		for x := 11; x <= 21; x++ {
			inStem := x >= 11 && x <= 13
			inTopBar := y >= 9 && y <= 11 && x <= 17
			inBotBar := y >= 20 && y <= 22 && x <= 17

			bdx := float64(x) - 16.0
			bdy := float64(y) - 15.5
			bdist := math.Hypot(bdx, bdy)
			inBow := x >= 16 && bdist >= 4.0 && bdist <= 6.5

			if inStem || inTopBar || inBotBar || inBow {
				img.SetNRGBA(x, y, accent)
			}
		}
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
