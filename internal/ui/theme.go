package ui

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

type palette struct {
	Dark         bool
	Canvas       ui.Color
	Surface      ui.Color
	SurfaceSoft  ui.Color
	SurfaceHover ui.Color
	Border       ui.Color
	BorderFocus  ui.Color
	Text         ui.Color
	TextMuted    ui.Color
	TextDim      ui.Color
	Accent       ui.Color
	AccentHover  ui.Color
	AccentText   ui.Color
	AccentSoft   ui.Color
	Danger       ui.Color
	DangerSoft   ui.Color
	Warning      ui.Color
	WarningSoft  ui.Color
	Success      ui.Color
	SuccessSoft  ui.Color
}

func makePalette(
	dark bool,
	canvas, surface, surfaceSoft, surfaceHover string,
	border, borderFocus string,
	text, textMuted, textDim string,
	accent, accentHover, accentText string,
	danger, warning, success string,
) palette {
	accentCol := ui.Hex(accent)
	dangerCol := ui.Hex(danger)
	warningCol := ui.Hex(warning)
	successCol := ui.Hex(success)

	tintAlpha := float32(0.11)
	if dark {
		tintAlpha = 0.16
	}

	return palette{
		Dark:         dark,
		Canvas:       ui.Hex(canvas),
		Surface:      ui.Hex(surface),
		SurfaceSoft:  ui.Hex(surfaceSoft),
		SurfaceHover: ui.Hex(surfaceHover),
		Border:       ui.Hex(border),
		BorderFocus:  ui.Hex(borderFocus),
		Text:         ui.Hex(text),
		TextMuted:    ui.Hex(textMuted),
		TextDim:      ui.Hex(textDim),
		Accent:       accentCol,
		AccentHover:  ui.Hex(accentHover),
		AccentText:   ui.Hex(accentText),
		AccentSoft:   accentCol.Alpha(tintAlpha),
		Danger:       dangerCol,
		DangerSoft:   dangerCol.Alpha(tintAlpha),
		Warning:      warningCol,
		WarningSoft:  warningCol.Alpha(tintAlpha),
		Success:      successCol,
		SuccessSoft:  successCol.Alpha(tintAlpha),
	}
}

var darkPalette = makePalette(
	true,
	"#131519", "#1B1E24", "#22262E", "#282D37",
	"#272B33", "#4B5563",
	"#ECEFF4", "#9AA3B2", "#697282",
	"#C98A4B", "#D69A5E", "#141210",
	"#E06C75", "#D19A66", "#57B887",
)

var lightPalette = makePalette(
	false,
	"#FAFAFB", "#FFFFFF", "#F1F3F6", "#E8ECF1",
	"#E6E9EF", "#B8C1CE",
	"#171A1F", "#5F6878", "#8E97A6",
	"#A96828", "#93581F", "#FFFFFF",
	"#C53030", "#A96828", "#1F7A4C",
)

func paletteFor(dark bool) palette {
	if dark {
		return darkPalette
	}
	return lightPalette
}

func resolveDarkMode(themePref string, c *ui.Context) bool {
	switch strings.ToLower(strings.TrimSpace(themePref)) {
	case "dark":
		return true
	case "light":
		return false
	default:
		if c != nil && c.Theme() != nil {
			return c.Theme().Dark
		}
		return false
	}
}

func buildDorothyTheme(dark bool) *ui.Theme {
	colors := paletteFor(dark)
	var t *ui.Theme
	if dark {
		t = ui.DarkTheme()
	} else {
		t = ui.LightTheme()
	}
	t.Dark = dark
	t.Background = colors.Canvas
	t.Surface = colors.Surface
	t.SurfaceHover = colors.SurfaceHover
	t.SurfacePressed = colors.SurfaceHover
	t.Border = colors.Border
	t.Text = colors.Text
	t.TextMuted = colors.TextMuted
	t.Accent = colors.Accent
	t.AccentHover = colors.AccentHover
	t.AccentPressed = colors.AccentHover
	t.AccentText = colors.AccentText
	t.InactiveAccent = colors.Accent.Alpha(0.7)
	t.Danger = colors.Danger
	t.Warning = colors.Warning
	t.Success = colors.Success
	t.Selection = colors.Accent.Alpha(0.24)
	t.Focus = colors.BorderFocus
	t.FocusRingWidth = 1.5
	t.FocusRingOffset = 1
	t.Scrollbar = colors.BorderFocus
	t.ScrollbarWidth = 5
	t.Radius = 8
	t.Spacing = 4
	t.FontSize = 13.5
	return t
}

func buildMarkdownTheme(colors palette) *markdown.Theme {
	return &markdown.Theme{
		FontSize:            13.5,
		LineHeight:          1.58,
		CodeLineHeight:      1.42,
		Text:                colors.Text,
		Muted:               colors.TextMuted,
		Strong:              colors.Text,
		StrongWeight:        600,
		Link:                colors.Accent,
		Code:                colors.Text,
		CodeBackground:      colors.SurfaceSoft,
		CodeSize:            0.88,
		BlockSpacing:        0.72,
		ItemSpacing:         0.28,
		QuoteBar:            colors.BorderFocus,
		QuoteBarWidth:       2.5,
		QuoteText:           colors.TextMuted,
		Rule:                colors.Border,
		CodeBlockBackground: colors.Surface,
		CodeBlockBorder:     colors.Border,
		CodeBlockRadius:     8,
		CodeBlockPadding:    0.8,
		TableBorder:         colors.Border,
		TableHeader:         colors.SurfaceSoft,
	}
}

var (
	uiColorTransition = ui.ElementTransition{
		Colors:    true,
		Animation: &ui.Snappy,
	}
	uiSheetTransition = ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Scale: 0.98, Opacity: 0},
	}
)

func composerShadow(dark bool) ui.Color {
	if dark {
		return ui.Hex("#000000").Alpha(0.28)
	}
	return ui.Hex("#0F172A").Alpha(0.06)
}

func sheetShadow(dark bool) ui.Color {
	if dark {
		return ui.Hex("#000000").Alpha(0.42)
	}
	return ui.Hex("#0F172A").Alpha(0.14)
}

func applySheetChrome(backdrop, panel ui.Element, colors palette) {
	scrim := ui.Hex("#000000").Alpha(0.28)
	if colors.Dark {
		scrim = ui.Hex("#000000").Alpha(0.52)
	}
	backdrop.Background(scrim)
	panel.
		Background(colors.Surface).
		Border(1, colors.Border).
		Radius(14).
		Shadow(0, 12, 32, 0, sheetShadow(colors.Dark)).
		Transition(uiSheetTransition)
}

func uiGhostButton(c *ui.Context, key, label string, colors palette, active bool, showDot bool) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		PaddingX(7).
		PaddingY(4).
		Gap(4).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(6).
		Transition(uiColorTransition).
		Shrink(0)

	fg := colors.TextMuted
	if active {
		fg = colors.Text
		btn.Background(colors.SurfaceSoft)
	} else if btn.Hovered() || btn.Pressed() {
		fg = colors.Text
		btn.Background(colors.SurfaceHover)
	}

	btn.Children(func() {
		txt := ui.Text(c, label).FontSize(12.5).TextColor(fg).NoWrap()
		if active {
			txt.Bold()
		}
		if showDot {
			ui.Box(c).Size(5, 5).Radius(2.5).Background(colors.Accent).Shrink(0)
		}
	})
	return btn
}

func uiCompactButton(c *ui.Context, key, label string, colors palette, primary, danger bool) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		PaddingX(10).
		PaddingY(5).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(7).
		Transition(uiColorTransition).
		Shrink(0)

	var bg, hoverBg, fg, border ui.Color
	switch {
	case primary:
		bg, hoverBg, fg, border = colors.Accent, colors.AccentHover, colors.AccentText, ui.Transparent
	case danger:
		bg, hoverBg, fg, border = ui.Transparent, colors.DangerSoft, colors.Danger, ui.Transparent
	default:
		bg, hoverBg, fg, border = colors.SurfaceSoft, colors.SurfaceHover, colors.Text, colors.Border
	}

	fill := bg
	if btn.Hovered() || btn.Pressed() {
		fill = hoverBg
	}

	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawFill, drawBorder := fill, border
		if btn.IsDisabled() {
			drawFill = colors.SurfaceSoft
			drawBorder = ui.Transparent
		}
		if drawFill != ui.Transparent {
			p.Fill(r, drawFill, 7)
		}
		if drawBorder != ui.Transparent {
			p.Stroke(r, drawBorder, 7, 1)
		}
	}).Children(func() {
		txtCol := fg
		if btn.IsDisabled() {
			txtCol = colors.TextDim
		}
		ui.Text(c, label).FontSize(12).TextColor(txtCol).NoWrap()
	})
	return btn
}

func uiQuietAction(c *ui.Context, key, label string, colors palette, danger bool) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		PaddingX(6).
		PaddingY(3).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(5).
		Transition(uiColorTransition).
		Shrink(0)

	fg := colors.TextMuted
	if danger {
		fg = colors.TextMuted
		if btn.Hovered() || btn.Pressed() {
			fg = colors.Danger
			btn.Background(colors.DangerSoft)
		}
	} else if btn.Hovered() || btn.Pressed() {
		fg = colors.Text
		btn.Background(colors.SurfaceHover)
	}

	btn.Children(func() {
		ui.Text(c, label).FontSize(11.5).TextColor(fg).NoWrap()
	})
	return btn
}

func uiChoicePill(c *ui.Context, key, label string, selected bool, colors palette) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		PaddingX(10).
		PaddingY(5).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(8).
		Transition(uiColorTransition).
		Shrink(0)

	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		bg, border := colors.Surface, colors.Border
		if selected {
			bg, border = colors.AccentSoft, colors.Accent
		} else if btn.Hovered() || btn.Pressed() {
			bg = colors.SurfaceHover
		}
		p.Fill(r, bg, 8)
		p.Stroke(r, border, 8, 1)
	}).Children(func() {
		fg := colors.Text
		if selected {
			fg = colors.Accent
		}
		txt := ui.Text(c, label).FontSize(12).TextColor(fg).NoWrap()
		if selected {
			txt.Bold()
		}
	})
	return btn
}

func uiSegmentedControl(c *ui.Context, key string, selected *int, labels []string, colors palette) {
	tabs := ui.TabsBase(c.Key(key), selected, len(labels))
	tabs.List.
		FillWidth().
		Gap(2).
		Padding(2).
		Background(colors.SurfaceSoft).
		Radius(9).
		Children(func() {
			for i, lbl := range labels {
				active := *selected == i
				tab := tabs.Tab(i).
					Grow(1).
					PaddingX(8).
					PaddingY(5).
					Center().
					Cursor(ui.CursorPointer).
					Radius(7)
				fg := colors.TextMuted
				if active {
					fg = colors.Text
					tab.Background(colors.Surface).Border(1, colors.Border)
				} else if tab.Hovered() {
					fg = colors.Text
				}
				tab.Children(func() {
					txt := ui.Text(c, lbl).FontSize(12.5).TextColor(fg).NoWrap()
					if active {
						txt.Bold()
					}
				})
			}
		})
}

func uiFieldRow(c *ui.Context, key, label string, value *string, placeholder string, colors palette) {
	ui.Column(c).FillWidth().Gap(5).Children(func() {
		if label != "" {
			ui.Text(c, label).FontSize(12).TextColor(colors.TextMuted)
		}
		ui.Row(c).
			FillWidth().
			PaddingX(10).
			PaddingY(7).
			AlignItems(ui.Center).
			Background(colors.Canvas).
			Border(1, colors.Border).
			Radius(8).
			Children(func() {
				ui.TextInputBase(c.Key(key), value).
					Grow(1).
					Placeholder(placeholder).
					FontSize(12.5).
					TextColor(colors.Text)
			})
	})
}

func uiChevron(c *ui.Context, deg float32, color ui.Color) ui.Element {
	return ui.Box(c).Size(12, 12).Shrink(0).Rotate(deg).Draw(func(p *ui.Painter, r ui.Rect) {
		var path ui.Path
		path.MoveTo(r.X+4, r.Y+2.5).LineTo(r.X+8.5, r.Y+6).LineTo(r.X+4, r.Y+9.5)
		p.StrokePath(&path, 1.4, color)
	})
}

func uiPulseDot(c *ui.Context, color ui.Color, size float32, pulse bool) ui.Element {
	box := size + 4
	return ui.Box(c).Size(box, box).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		if pulse {
			const period = 1600
			ms := float64(p.Now().UnixMilli() % period)
			t := float32(ms / period)
			p.After(120 * time.Millisecond)
			ringR := size/2 + t*2.5
			ringRect := ui.Rect{X: cx - ringR, Y: cy - ringR, W: ringR * 2, H: ringR * 2}
			p.Stroke(ringRect, color.Alpha((1-t)*0.7), ringR, 1.2)
		}
		dotRect := ui.Rect{X: cx - size/2, Y: cy - size/2, W: size, H: size}
		p.Fill(dotRect, color, size/2)
	})
}

func uiCloseIconButton(c *ui.Context, key string, colors palette) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		Size(26, 26).
		Label("关闭").
		Cursor(ui.CursorPointer).
		Radius(6).
		Transition(uiColorTransition).
		Shrink(0)
	hovered := btn.Hovered()
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		icon := colors.TextMuted
		if hovered {
			p.Fill(r, colors.SurfaceHover, 6)
			icon = colors.Text
		}
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		var path ui.Path
		path.MoveTo(cx-4, cy-4).LineTo(cx+4, cy+4)
		path.MoveTo(cx+4, cy-4).LineTo(cx-4, cy+4)
		p.StrokePath(&path, 1.3, icon)
	})
	return btn
}

func uiWindowButtons(c *ui.Context, controls *WindowControls, colors palette) {
	ui.Row(c).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
		// Minimize button
		minBtn := ui.ButtonBase(c.Key("win-minimize")).
			Size(26, 26).
			Label("最小化").
			Cursor(ui.CursorPointer).
			Radius(6).
			Transition(uiColorTransition)
		minHover := minBtn.Hovered()
		minBtn.Draw(func(p *ui.Painter, r ui.Rect) {
			icon := colors.TextMuted
			if minHover {
				p.Fill(r, colors.SurfaceHover, 6)
				icon = colors.Text
			}
			cx, cy := r.X+r.W/2, r.Y+r.H/2
			var path ui.Path
			path.MoveTo(cx-4.5, cy+0.5).LineTo(cx+4.5, cy+0.5)
			p.StrokePath(&path, 1.3, icon)
		})
		if minBtn.Clicked() && controls != nil && controls.Minimize != nil {
			controls.Minimize()
		}

		// Close-to-tray button
		closeBtn := ui.ButtonBase(c.Key("win-close")).
			Size(26, 26).
			Label("收起到托盘").
			Cursor(ui.CursorPointer).
			Radius(6).
			Transition(uiColorTransition)
		closeHover := closeBtn.Hovered()
		closeBtn.Draw(func(p *ui.Painter, r ui.Rect) {
			icon := colors.TextMuted
			if closeHover {
				p.Fill(r, colors.SurfaceHover, 6)
				icon = colors.Text
			}
			cx, cy := r.X+r.W/2, r.Y+r.H/2
			var path ui.Path
			path.MoveTo(cx-4, cy-4).LineTo(cx+4, cy+4)
			path.MoveTo(cx+4, cy-4).LineTo(cx-4, cy+4)
			p.StrokePath(&path, 1.3, icon)
		})
		if closeBtn.Clicked() && controls != nil && controls.Close != nil {
			controls.Close()
		}
	})
}
