package ui

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

// Font stacks. mygo resolves each comma-separated family against the app's
// and the system's fonts, so the serif face is used where installed and the
// UI font draws the rest; nothing is bundled.
const (
	fontDisplay = "Noto Serif SC, Source Han Serif SC, Songti SC, Georgia, SimSun"
	fontUI      = "Segoe UI Variable Text, Segoe UI, Microsoft YaHei UI, PingFang SC, system-ui"
	fontMono    = "Cascadia Mono, JetBrains Mono, Consolas, monospace"
)

type fontFamilyOption struct {
	id    string
	label string
	stack string
}

var chatFontOptions = []fontFamilyOption{
	{id: "", label: "跟随系统", stack: fontUI},
	{id: "Microsoft YaHei UI", label: "微软雅黑", stack: "Microsoft YaHei UI, Microsoft YaHei, PingFang SC, system-ui"},
	{id: "SimSun", label: "宋体", stack: "Noto Serif SC, Source Han Serif SC, Songti SC, SimSun, Georgia, serif"},
	{id: "KaiTi", label: "楷体", stack: "KaiTi, Kaiti SC, STKaiti, BiauKai, serif"},
}

func resolveChatFontOption(pref string) fontFamilyOption {
	trimmed := strings.TrimSpace(pref)
	if trimmed == "" || strings.EqualFold(trimmed, "system") {
		return chatFontOptions[0]
	}
	for _, opt := range chatFontOptions {
		if strings.EqualFold(opt.id, trimmed) || opt.label == trimmed {
			return opt
		}
	}
	return fontFamilyOption{
		id:    trimmed,
		label: trimmed,
		stack: trimmed + ", " + fontUI,
	}
}

func resolveChatFontStack(pref string) string {
	return resolveChatFontOption(pref).stack
}

func chatFontLabel(pref string) string {
	return resolveChatFontOption(pref).label
}

func nextChatFontFamily(pref string) string {
	cur := resolveChatFontOption(pref)
	for i, opt := range chatFontOptions {
		if strings.EqualFold(opt.id, cur.id) {
			return chatFontOptions[(i+1)%len(chatFontOptions)].id
		}
	}
	return chatFontOptions[0].id
}

// palette mirrors ds-dot's "玫瑰与信笺" (light) and "夜樱与梅紫" (dark) tokens:
// warm ivory & rose-plum neutrals paired with rose-berry accents.
type palette struct {
	Dark        bool
	Canvas      ui.Color
	Surface     ui.Color
	Surface2    ui.Color
	Bubble      ui.Color
	Hover       ui.Color
	Line        ui.Color
	LineStrong  ui.Color
	Text        ui.Color
	Text2       ui.Color
	Text3       ui.Color
	Accent      ui.Color
	AccentHover ui.Color
	AccentSoft  ui.Color
	OnAccent    ui.Color
	Success     ui.Color
	Danger      ui.Color
	DangerSoft  ui.Color
	Scrim       ui.Color
	ShadowPop   ui.Color
	ShadowSoft  ui.Color
}

var lightPalette = palette{
	Canvas:      ui.Hex("#FAF7F4"),
	Surface:     ui.Hex("#FFFFFF"),
	Surface2:    ui.Hex("#F3ECE7"),
	Bubble:      ui.Hex("#F3ECE7"),
	Hover:       ui.Hex("#2B2127").Alpha(0.05),
	Line:        ui.Hex("#E6DCE0"),
	LineStrong:  ui.Hex("#D4C4CB"),
	Text:        ui.Hex("#2B2127"),
	Text2:       ui.Hex("#5D4E57"),
	Text3:       ui.Hex("#867680"),
	Accent:      ui.Hex("#A83862"),
	AccentHover: ui.Hex("#8C2B4F"),
	AccentSoft:  ui.Hex("#F7EAEF"),
	OnAccent:    ui.Hex("#FFFFFF"),
	Success:     ui.Hex("#2F7D4F"),
	Danger:      ui.Hex("#B42318"),
	DangerSoft:  ui.Hex("#B42318").Alpha(0.08),
	Scrim:       ui.Hex("#1C1419").Alpha(0.24),
	ShadowPop:   ui.Hex("#2B2127").Alpha(0.14),
	ShadowSoft:  ui.Hex("#2B2127").Alpha(0.05),
}

var darkPalette = palette{
	Dark:        true,
	Canvas:      ui.Hex("#161317"),
	Surface:     ui.Hex("#1F1A20"),
	Surface2:    ui.Hex("#282129"),
	Bubble:      ui.Hex("#282129"),
	Hover:       ui.Hex("#F1E9ED").Alpha(0.06),
	Line:        ui.Hex("#312832"),
	LineStrong:  ui.Hex("#443846"),
	Text:        ui.Hex("#F1E9ED"),
	Text2:       ui.Hex("#C2B3BC"),
	Text3:       ui.Hex("#8F7F89"),
	Accent:      ui.Hex("#E58AAA"),
	AccentHover: ui.Hex("#F0A3BE"),
	AccentSoft:  ui.Hex("#2D1F28"),
	OnAccent:    ui.Hex("#1D1218"),
	Success:     ui.Hex("#5CB883"),
	Danger:      ui.Hex("#E5776B"),
	DangerSoft:  ui.Hex("#E5776B").Alpha(0.12),
	Scrim:       ui.Hex("#0A080C").Alpha(0.46),
	ShadowPop:   ui.Hex("#000000").Alpha(0.45),
	ShadowSoft:  ui.Transparent,
}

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

func buildDorothyTheme(dark bool, fontSize float32, fontStack string) *ui.Theme {
	colors := paletteFor(dark)
	if fontSize <= 0 {
		fontSize = 14
	}
	if strings.TrimSpace(fontStack) == "" {
		fontStack = fontUI
	}
	var t *ui.Theme
	if dark {
		t = ui.DarkTheme()
	} else {
		t = ui.LightTheme()
	}
	t.Dark = dark
	t.Font = fontStack
	t.Background = colors.Canvas
	t.Surface = colors.Surface
	t.SurfaceHover = colors.Hover
	t.SurfacePressed = colors.Hover
	t.Border = colors.Line
	t.Text = colors.Text
	t.TextMuted = colors.Text2
	t.Accent = colors.Accent
	t.AccentHover = colors.AccentHover
	t.AccentPressed = colors.AccentHover
	t.AccentText = colors.OnAccent
	t.InactiveAccent = colors.Accent.Alpha(0.7)
	t.Danger = colors.Danger
	t.Success = colors.Success
	t.Selection = colors.Accent.Alpha(0.22)
	t.Focus = colors.Accent.Alpha(0.5)
	t.FocusRingWidth = 1.5
	t.FocusRingOffset = 1
	t.Scrollbar = colors.LineStrong
	t.ScrollbarWidth = 5
	t.Radius = 8
	t.Spacing = 4
	t.FontSize = fontSize
	return t
}

func buildMarkdownTheme(colors palette, fontSize float32, fontStack string) *markdown.Theme {
	if fontSize <= 0 {
		fontSize = 14
	}
	if strings.TrimSpace(fontStack) == "" {
		fontStack = fontUI
	}
	return &markdown.Theme{
		Font:                fontStack,
		CodeFont:            fontMono,
		FontSize:            fontSize,
		LineHeight:          1.6,
		CodeLineHeight:      1.42,
		Text:                colors.Text,
		Muted:               colors.Text3,
		Strong:              colors.Text,
		StrongWeight:        600,
		Link:                colors.Accent,
		Code:                colors.Text,
		CodeBackground:      colors.Surface2,
		CodeSize:            0.89,
		BlockSpacing:        0.6,
		ItemSpacing:         0.22,
		QuoteBar:            colors.LineStrong,
		QuoteBarWidth:       2,
		QuoteText:           colors.Text2,
		Rule:                colors.Line,
		CodeBlockBackground: colors.Surface,
		CodeBlockBorder:     colors.Line,
		CodeBlockRadius:     10,
		CodeBlockPadding:    0.8,
		TableBorder:         colors.Line,
		TableHeader:         colors.Surface2,
	}
}

var (
	uiColorTransition = ui.ElementTransition{
		Colors:    true,
		Animation: &ui.Snappy,
	}
	uiPopTransition = ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Scale: 0.98, Y: 4, Opacity: 0},
	}
)

// --- Shared primitives ---

type iconButtonSize int

const (
	iconBtnBar    iconButtonSize = iota // 32px, 18px glyph (.ib)
	iconBtnWindow                       // 28px, 16px glyph (.win .ib)
	iconBtnSmall                        // 26px, 14px glyph (.ib.sm)
)

// uiIconButton is an icon-only button; label names it for assistive tech and tests.
func uiIconButton(c *ui.Context, key, label string, icon *ui.SVG, size iconButtonSize, colors palette, active bool) ui.Element {
	return uiIconButtonStyled(c, key, label, icon, size, colors, active, ui.Color{}, false)
}

func uiIconButtonStyled(c *ui.Context, key, label string, icon *ui.SVG, size iconButtonSize, colors palette, active bool, tint ui.Color, dangerHover bool) ui.Element {
	box, glyph, radius, fg := float32(32), float32(18), float32(8), colors.Text2
	switch size {
	case iconBtnWindow:
		box, glyph, fg = 28, 16, colors.Text3
	case iconBtnSmall:
		box, glyph, radius, fg = 26, 14, 6, colors.Text3
	}
	if tint.A > 0 {
		fg = tint
	}
	btn := ui.ButtonBase(c.Key(key)).
		Size(box, box).
		Label(label).
		Tooltip(label).
		Center().
		Cursor(ui.CursorPointer).
		Radius(radius).
		Transition(uiColorTransition).
		Shrink(0)
	switch {
	case active:
		btn.Background(colors.Surface2)
		if tint.A == 0 {
			fg = colors.Text
		}
	case btn.Hovered() || btn.Pressed():
		btn.Background(colors.Hover)
		if dangerHover {
			fg = colors.Danger
		} else if tint.A == 0 {
			fg = colors.Text
		}
	}
	btn.Children(func() {
		ui.Icon(c, icon).FontSize(glyph).TextColor(fg)
	})
	return btn
}

type buttonVariant int

const (
	btnPrimary buttonVariant = iota
	btnQuiet
	btnGhost
)

// uiButton is the .btn family: 32px, radius 9, optional leading icon.
func uiButton(c *ui.Context, key, label string, icon *ui.SVG, variant buttonVariant, colors palette, disabled bool) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		Height(32).
		PaddingX(14).
		Gap(6).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(9).
		Transition(uiColorTransition).
		Disabled(disabled).
		Shrink(0)
	hot := !disabled && (btn.Hovered() || btn.Pressed())
	fg := colors.Text
	switch variant {
	case btnPrimary:
		bg := colors.Accent
		if hot {
			bg = colors.AccentHover
		}
		btn.Background(bg)
		fg = colors.OnAccent
	case btnQuiet:
		btn.Background(colors.Surface2)
		if hot {
			btn.Background(colors.LineStrong)
		}
	case btnGhost:
		btn.PaddingX(10)
		fg = colors.Text2
		if hot {
			btn.Background(colors.Hover)
			fg = colors.Text
		}
	}
	if disabled {
		btn.Opacity(0.5)
	}
	btn.Children(func() {
		if icon != nil {
			ui.Icon(c, icon).FontSize(14).TextColor(fg)
		}
		ui.Text(c, label).FontSize(12.5).FontWeight(500).TextColor(fg).NoWrap()
	})
	return btn
}

// uiQChip is a 26px pill: reminder quick times and agent picks.
func uiQChip(c *ui.Context, key, label string, icon *ui.SVG, pressed bool, colors palette) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		Height(26).
		PaddingX(10).
		Gap(4).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(13).
		Transition(uiColorTransition).
		Shrink(0)
	bg, border, fg := colors.Surface, colors.LineStrong, colors.Text2
	switch {
	case pressed:
		bg, border, fg = colors.AccentSoft, colors.Accent, colors.Accent
	case btn.Hovered() || btn.Pressed():
		fg = colors.Text
	}
	btn.Background(bg).Border(1, border).Children(func() {
		if icon != nil {
			ui.Icon(c, icon).FontSize(12).TextColor(fg)
		}
		ui.Text(c, label).FontSize(12).TextColor(fg).FontFeatures("tnum").NoWrap()
	})
	return btn
}

// uiSegmentedControl is the .seg control. counts, when given, trail each label in text-3.
func uiSegmentedControl(c *ui.Context, key string, selected *int, labels, counts []string, colors palette) ui.Element {
	tabs := ui.TabsBase(c.Key(key), selected, len(labels))
	tabs.List.
		FillWidth().
		Gap(2).
		Padding(3).
		Background(colors.Surface2).
		Radius(10).
		Children(func() {
			for i, lbl := range labels {
				active := *selected == i
				tab := tabs.Tab(i).
					Grow(1).
					Height(28).
					Gap(5).
					Center().
					Cursor(ui.CursorPointer).
					Radius(7).
					Transition(uiColorTransition)
				fg := colors.Text2
				if active {
					fg = colors.Text
					tab.Background(colors.Surface).Border(1, colors.Line).Shadow(0, 1, 2, 0, colors.ShadowSoft)
				} else if tab.Hovered() {
					fg = colors.Text
				}
				tab.Children(func() {
					txt := ui.Text(c, lbl).FontSize(12.5).TextColor(fg).NoWrap()
					if active {
						txt.FontWeight(500)
					}
					if i < len(counts) && counts[i] != "" {
						ui.Text(c, counts[i]).FontSize(12.5).TextColor(colors.Text3).FontFeatures("tnum").NoWrap()
					}
				})
			}
		})
	return tabs.List
}

// uiField is the 34px .field input.
func uiField(c *ui.Context, key string, value *string, placeholder, label string, mono bool, colors palette) ui.Element {
	row := ui.Row(c.Key(key + "-box")).
		FillWidth().
		Height(34).
		PaddingX(11).
		AlignItems(ui.Center).
		Background(colors.Surface).
		Radius(9).
		Transition(uiColorTransition)
	border := colors.LineStrong
	row.Children(func() {
		in := ui.TextInputBase(c.Key(key), value).
			Grow(1).
			Placeholder(placeholder).
			FontSize(13).
			TextColor(colors.Text)
		if label != "" {
			in.Label(label)
		}
		if mono {
			in.Font(fontMono).FontSize(12.5)
		}
		if in.Focused() {
			border = colors.Accent
		}
	})
	row.Border(1, border)
	return row
}

// uiCard is the .card container: rows inside are separated by uiRowDivider.
func uiCard(c *ui.Context, key string, colors palette) ui.Element {
	return ui.Column(c.Key(key)).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(14).
		Clip()
}

// uiRowDivider draws the hairline between two rows of a card.
func uiRowDivider(c *ui.Context, colors palette) {
	ui.Box(c).FillWidth().Height(1).Background(colors.Line).Shrink(0)
}

// uiSectionLabel is the .label caption above a card, with an optional meta on the right.
func uiSectionLabel(c *ui.Context, label, meta string, colors palette) {
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Padding(0, 2).Gap(8).Children(func() {
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(colors.Text2).NoWrap()
		if meta != "" {
			ui.Text(c, meta).FontSize(11.5).TextColor(colors.Text3).FontFeatures("tnum").NoWrap()
		}
	})
}

// uiDotAvatar renders Dorothy's (桃乐丝) multi-color pink-whale avatar SVG.
func uiDotAvatar(c *ui.Context, size float32) ui.Element {
	return ui.Image(c, iconDotAvatar).Size(size, size).Shrink(0)
}

// uiSeal is the round monogram badge used for secondary agent entries.
func uiSeal(c *ui.Context, text string, size, fontSize float32, bg, fg ui.Color, serif bool) {
	ui.Box(c).Size(size, size).Radius(size / 2).Background(bg).Center().Shrink(0).Children(func() {
		t := ui.Text(c, text).FontSize(fontSize).FontWeight(600).TextColor(fg).LineHeight(1).NoWrap()
		if serif {
			t.Font(fontDisplay)
		}
	})
}

func uiDot(c *ui.Context, color ui.Color, size float32) {
	ui.Box(c).Size(size, size).Radius(size / 2).Background(color).Shrink(0)
}

func uiVSep(c *ui.Context, colors palette) {
	ui.Box(c).Width(1).Height(16).Margin(0, 4).Background(colors.LineStrong).Shrink(0)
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

// uiWindowButtons are the frameless window's minimize and close-to-tray buttons.
func uiWindowButtons(c *ui.Context, controls *WindowControls, colors palette) {
	ui.Row(c).AlignItems(ui.Center).Shrink(0).Children(func() {
		if uiIconButton(c, "win-minimize", "最小化", iconMinus, iconBtnWindow, colors, false).Clicked() && controls != nil && controls.Minimize != nil {
			controls.Minimize()
		}
		if uiIconButton(c, "win-close", "收起到托盘", iconX, iconBtnWindow, colors, false).Clicked() && controls != nil && controls.Close != nil {
			controls.Close()
		}
	})
}

// uiSwitchPill draws just the 34x20 brass toggle pill visual inside a SwitchBase container.
func uiSwitchPill(c *ui.Context, checked, hot bool, colors palette) ui.Element {
	bg := colors.LineStrong
	if checked {
		bg = colors.Accent
		if hot {
			bg = colors.AccentHover
		}
	} else if hot {
		bg = colors.Text3
	}
	return ui.Box(c).
		Size(34, 20).
		Radius(10).
		Background(bg).
		Transition(uiColorTransition).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			knobX := r.X + 2
			if checked {
				knobX = r.X + r.W - 18
			}
			p.Fill(ui.Rect{X: knobX, Y: r.Y + 2, W: 16, H: 16}, ui.Hex("#ffffff"), 8)
		})
}

// uiSwitch draws a standalone 34x20 brass pill toggle using mygo's SwitchBase for RoleSwitch accessibility.
func uiSwitch(c *ui.Context, key, label string, on *bool, colors palette) ui.Element {
	sw := ui.SwitchBase(c.Key(key), on).
		Size(34, 20).
		Radius(10).
		Label(label).
		Cursor(ui.CursorPointer).
		Shrink(0)
	checked := *on
	hot := sw.Hovered() || sw.Pressed()
	sw.Children(func() {
		uiSwitchPill(c, checked, hot, colors)
	})
	return sw
}

// uiChipButton is the compact 26px .chip-btn used on stream event cards.
func uiChipButton(c *ui.Context, key, label string, plain bool, colors palette) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).
		Height(26).
		PaddingX(10).
		Radius(7).
		Center().
		Label(label).
		Cursor(ui.CursorPointer).
		Transition(uiColorTransition).
		Shrink(0)
	fg := colors.Text
	if plain {
		fg = colors.Text2
		if btn.Hovered() || btn.Pressed() {
			btn.Background(colors.Hover)
			fg = colors.Text
		}
	} else {
		btn.Background(colors.Surface).Border(1, colors.LineStrong)
		if btn.Hovered() || btn.Pressed() {
			btn.Background(colors.Surface2)
		}
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(fg).NoWrap()
	})
	return btn
}
