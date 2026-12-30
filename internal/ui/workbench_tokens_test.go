package ui

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"golang.org/x/net/html"
)

func srgbChannelLinear(v uint8) float64 {
	c := float64(v) / 255.0
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func relativeLuminance(c ui.Color) float64 {
	return 0.2126*srgbChannelLinear(c.R) +
		0.7152*srgbChannelLinear(c.G) +
		0.0722*srgbChannelLinear(c.B)
}

func compositeOver(fg, bg ui.Color) ui.Color {
	a := float64(fg.A) / 255.0
	if a >= 1 {
		return ui.Color{R: fg.R, G: fg.G, B: fg.B, A: 255}
	}
	if a <= 0 {
		return ui.Color{R: bg.R, G: bg.G, B: bg.B, A: 255}
	}
	blend := func(f, b uint8) uint8 {
		v := math.Round(float64(f)*a + float64(b)*(1-a))
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	return ui.Color{
		R: blend(fg.R, bg.R),
		G: blend(fg.G, bg.G),
		B: blend(fg.B, bg.B),
		A: 255,
	}
}

func wcagContrastRatio(fg, bg ui.Color) float64 {
	fg = compositeOver(fg, bg)
	l1 := relativeLuminance(fg)
	l2 := relativeLuminance(bg)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func assertColorHex(t *testing.T, name string, got ui.Color, wantHex string) {
	t.Helper()
	want := ui.Hex(wantHex)
	if got != want {
		t.Errorf("%s = %s (rgba=%d,%d,%d,%d), want %s (rgba=%d,%d,%d,%d)",
			name, colorToCSS(got), got.R, got.G, got.B, got.A,
			wantHex, want.R, want.G, want.B, want.A)
	}
}

// TestThemeDualPaletteExactHexFidelity verifies every light ("玫瑰与信笺") and
// dark ("夜樱与梅紫") color token against docs/design/desktop-workbench/DESIGN.md.
func TestThemeDualPaletteExactHexFidelity(t *testing.T) {
	light := paletteFor(false)
	if light.Dark {
		t.Fatalf("expected light palette Dark=false")
	}
	assertColorHex(t, "light.Canvas", light.Canvas, "#FAF7F4")
	assertColorHex(t, "light.Surface", light.Surface, "#FFFFFF")
	assertColorHex(t, "light.Surface2", light.Surface2, "#F3ECE7")
	assertColorHex(t, "light.Bubble", light.Bubble, "#F5E5EB")
	assertColorHex(t, "light.OnBubble", light.OnBubble, "#2B2127")
	assertColorHex(t, "light.Line", light.Line, "#E6DCE0")
	assertColorHex(t, "light.LineStrong", light.LineStrong, "#D4C4CB")
	assertColorHex(t, "light.ControlBorder", light.ControlBorder, "#8F7D87")
	assertColorHex(t, "light.Text", light.Text, "#2B2127")
	assertColorHex(t, "light.Text2", light.Text2, "#5D4E57")
	assertColorHex(t, "light.Text3", light.Text3, "#74636E")
	assertColorHex(t, "light.Accent", light.Accent, "#A83862")
	assertColorHex(t, "light.AccentHover", light.AccentHover, "#8C2B4F")
	assertColorHex(t, "light.AccentSoft", light.AccentSoft, "#F7EAEF")
	assertColorHex(t, "light.OnAccent", light.OnAccent, "#FFFFFF")
	assertColorHex(t, "light.OnAccentSoft", light.OnAccentSoft, "#851B47")
	assertColorHex(t, "light.Success", light.Success, "#2F7D4F")
	assertColorHex(t, "light.OnSuccess", light.OnSuccess, "#FFFFFF")
	assertColorHex(t, "light.SuccessSoft", light.SuccessSoft, "#E9F5EE")
	assertColorHex(t, "light.Warning", light.Warning, "#9A5B13")
	assertColorHex(t, "light.WarningSoft", light.WarningSoft, "#FEF6E7")
	assertColorHex(t, "light.WarningBanner", light.WarningBanner, "#FEF9EE")
	assertColorHex(t, "light.WarningLine", light.WarningLine, "#F2D9A6")
	assertColorHex(t, "light.Danger", light.Danger, "#B42318")
	assertColorHex(t, "light.OnDanger", light.OnDanger, "#FFFFFF")
	assertColorHex(t, "light.DangerSoft", light.DangerSoft, "#FDECEC")
	assertColorHex(t, "light.SelectionBar", light.SelectionBar, "#A83862")
	assertColorHex(t, "light.SwitchKnob", light.SwitchKnob, "#FFFFFF")
	assertColorHex(t, "light.SwitchOffTrack", light.SwitchOffTrack, "#8F7D87")

	dark := paletteFor(true)
	if !dark.Dark {
		t.Fatalf("expected dark palette Dark=true")
	}
	assertColorHex(t, "dark.Canvas", dark.Canvas, "#161317")
	assertColorHex(t, "dark.Surface", dark.Surface, "#1F1A20")
	assertColorHex(t, "dark.Surface2", dark.Surface2, "#282129")
	assertColorHex(t, "dark.Bubble", dark.Bubble, "#372433")
	assertColorHex(t, "dark.OnBubble", dark.OnBubble, "#F1E9ED")
	assertColorHex(t, "dark.Line", dark.Line, "#312832")
	assertColorHex(t, "dark.LineStrong", dark.LineStrong, "#443846")
	assertColorHex(t, "dark.ControlBorder", dark.ControlBorder, "#827385")
	assertColorHex(t, "dark.Text", dark.Text, "#F1E9ED")
	assertColorHex(t, "dark.Text2", dark.Text2, "#C2B3BC")
	assertColorHex(t, "dark.Text3", dark.Text3, "#AB99A5")
	assertColorHex(t, "dark.Accent", dark.Accent, "#E58AAA")
	assertColorHex(t, "dark.AccentHover", dark.AccentHover, "#F0A3BE")
	assertColorHex(t, "dark.AccentSoft", dark.AccentSoft, "#2D1F28")
	assertColorHex(t, "dark.OnAccent", dark.OnAccent, "#3F001C")
	assertColorHex(t, "dark.OnAccentSoft", dark.OnAccentSoft, "#FFB1C6")
	assertColorHex(t, "dark.Success", dark.Success, "#5CB883")
	assertColorHex(t, "dark.OnSuccess", dark.OnSuccess, "#002105")
	assertColorHex(t, "dark.SuccessSoft", dark.SuccessSoft, "#182A20")
	assertColorHex(t, "dark.Warning", dark.Warning, "#F0B96B")
	assertColorHex(t, "dark.WarningSoft", dark.WarningSoft, "#2D2314")
	assertColorHex(t, "dark.WarningBanner", dark.WarningBanner, "#261E12")
	assertColorHex(t, "dark.WarningLine", dark.WarningLine, "#594221")
	assertColorHex(t, "dark.Danger", dark.Danger, "#E5776B")
	assertColorHex(t, "dark.OnDanger", dark.OnDanger, "#410002")
	assertColorHex(t, "dark.DangerSoft", dark.DangerSoft, "#311B1D")
	assertColorHex(t, "dark.SelectionBar", dark.SelectionBar, "#E58AAA")
	assertColorHex(t, "dark.SwitchKnob", dark.SwitchKnob, "#FFFFFF")
	assertColorHex(t, "dark.SwitchOffTrack", dark.SwitchOffTrack, "#827385")
}

// TestThemeDualPaletteWCAGContrast verifies every foreground/background token
// pair in both light and dark themes meets WCAG 2.1 AA normal-text contrast (>= 4.5:1).
func TestThemeDualPaletteWCAGContrast(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    palette
	}{
		{"light", paletteFor(false)},
		{"dark", paletteFor(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.p
			pairs := []struct {
				label string
				fg    ui.Color
				bg    ui.Color
			}{
				{"Text on Canvas", p.Text, p.Canvas},
				{"Text on Surface", p.Text, p.Surface},
				{"Text on Surface2", p.Text, p.Surface2},
				{"OnBubble on Bubble", p.OnBubble, p.Bubble},
				{"Text2 on Surface", p.Text2, p.Surface},
				{"Text3 on Surface", p.Text3, p.Surface},
				{"OnAccent on Accent", p.OnAccent, p.Accent},
				{"OnAccentSoft on AccentSoft", p.OnAccentSoft, p.AccentSoft},
				{"OnSuccess on Success", p.OnSuccess, p.Success},
				{"Success on SuccessSoft (System App badge)", p.Success, p.SuccessSoft},
				{"Warning on WarningSoft (External Sandbox badge)", p.Warning, p.WarningSoft},
				{"Warning on WarningBanner (Offline / Sandbox strip)", p.Warning, p.WarningBanner},
				{"OnDanger on Danger", p.OnDanger, p.Danger},
				{"Danger on DangerSoft", p.Danger, p.DangerSoft},
			}
			for _, pair := range pairs {
				ratio := wcagContrastRatio(pair.fg, pair.bg)
				if ratio < 4.5 {
					t.Errorf("%s/%s contrast = %.2f:1 (fg=%s bg=%s), want >= 4.5:1",
						tc.name, pair.label, ratio, colorToCSS(pair.fg), colorToCSS(pair.bg))
				}
			}

			// WCAG 2.2 SC 1.4.11 Non-text contrast (>= 3:1) for focus rings,
			// interactive control borders, and switch knobs across all states.
			theme := buildDorothyTheme(p.Dark, 14, "")
			if theme.Focus != p.Accent || theme.Focus.A != 255 {
				t.Errorf("%s/buildDorothyTheme Focus = %+v, want opaque Accent %+v", tc.name, theme.Focus, p.Accent)
			}
			if theme.FocusRingWidth < 2 {
				t.Errorf("%s/buildDorothyTheme FocusRingWidth = %v, want >= 2", tc.name, theme.FocusRingWidth)
			}

			swOffTrack, swOffKnob := uiSwitchPillColors(false, false, p)
			swOffHotTrack, swOffHotKnob := uiSwitchPillColors(false, true, p)
			swOnTrack, swOnKnob := uiSwitchPillColors(true, false, p)
			swOnHotTrack, swOnHotKnob := uiSwitchPillColors(true, true, p)

			nonTextPairs := []struct {
				label string
				fg    ui.Color
				bg    ui.Color
			}{
				{"Focus on Canvas", theme.Focus, p.Canvas},
				{"Focus on Surface", theme.Focus, p.Surface},
				{"Focus on Surface2", theme.Focus, p.Surface2},
				{"ControlBorder on Canvas", p.ControlBorder, p.Canvas},
				{"ControlBorder on Surface", p.ControlBorder, p.Surface},
				{"ControlBorder on Surface2", p.ControlBorder, p.Surface2},
				{"SwitchKnob off on off-track", swOffKnob, swOffTrack},
				{"SwitchKnob off-hot on off-hot-track", swOffHotKnob, swOffHotTrack},
				{"SwitchKnob on on on-track", swOnKnob, swOnTrack},
				{"SwitchKnob on-hot on on-hot-track", swOnHotKnob, swOnHotTrack},
				{"CatalogClose idle on Surface", catalogOpenCloseIconColor(false, false, false, p), p.Surface},
				{"CatalogClose idle on Canvas", catalogOpenCloseIconColor(false, false, false, p), p.Canvas},
				{"CatalogClose active on AccentSoft", catalogOpenCloseIconColor(true, false, false, p), p.AccentSoft},
				{"CatalogClose row-hover on Surface2", catalogOpenCloseIconColor(false, true, false, p), p.Surface2},
				{"CatalogClose hot on Surface", catalogOpenCloseIconColor(false, false, true, p), p.Surface},
			}
			for _, pair := range nonTextPairs {
				ratio := wcagContrastRatio(pair.fg, pair.bg)
				if ratio < 3.0 {
					t.Errorf("%s/%s non-text contrast = %.2f:1 (fg=%s bg=%s), want >= 3.0:1",
						tc.name, pair.label, ratio, colorToCSS(pair.fg), colorToCSS(pair.bg))
				}
			}
		})
	}
}

// TestWorkbenchLayoutConstants verifies the unified desktop workbench geometry
// constants align with DESIGN.md, README.md, and existing compact defaults.
func TestWorkbenchLayoutConstants(t *testing.T) {
	checks := []struct {
		name string
		got  int
		want int
	}{
		{"TopBarHeight", TopBarHeight, 48},
		{"WorkbenchReferenceWidth", WorkbenchReferenceWidth, 1440},
		{"WorkbenchReferenceHeight", WorkbenchReferenceHeight, 900},
		{"ChatPaneWidth", ChatPaneWidth, 420},
		{"CatalogWidth", CatalogWidth, 236},
		{"CatalogSearchHeight", CatalogSearchHeight, 34},
		{"CatalogScopeHeight", CatalogScopeHeight, 30},
		{"CatalogRowIndent", CatalogRowIndent, 16},
		{"CompactWidth", CompactWidth, 460},
		{"CompactHeight", CompactHeight, 780},
		{"NarrowBreakpoint", NarrowBreakpoint, 760},
		{"SelectionBarWidth", SelectionBarWidth, 3},
		{"SwitchPillWidth", SwitchPillWidth, 40},
		{"SwitchPillHeight", SwitchPillHeight, 24},
		{"SwitchKnobSize", SwitchKnobSize, 20},
		{"SwitchKnobInset", SwitchKnobInset, 2},
		{"CompactWidth == defaultWidth", CompactWidth, defaultWidth},
		{"CompactHeight == defaultHeight", CompactHeight, defaultHeight},
		{"NarrowBreakpoint == wideSplitBreakpoint", NarrowBreakpoint, wideSplitBreakpoint},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestWorkbenchTrustDomainMappingAndFailClosed verifies 3-tier trust domain
// classification (including fail-closed spoofing rejection) and exact dual-theme tokens.
func TestWorkbenchTrustDomainMappingAndFailClosed(t *testing.T) {
	mcpOrigin := MCPAppSandboxOrigin("github", "ui://github-panel/pr-view")
	cases := []struct {
		name     string
		trust    AppTrustLevel
		origin   string
		isMCPApp bool
		want     WorkbenchTrustDomain
	}{
		{"built-in system app", AppTrustSystem, "dorothy-app://system-settings", false, TrustDomainSystem},
		{"built-in system app uppercase scheme", AppTrustSystem, "DOROTHY-APP://system-board", false, TrustDomainSystem},
		{"spoofed system trust with https origin fails closed", AppTrustSystem, "https://evil.example", false, TrustDomainExternalSandbox},
		{"spoofed system trust with empty origin fails closed", AppTrustSystem, "", false, TrustDomainExternalSandbox},
		{"spoofed external trust with dorothy-app origin fails closed", AppTrustExternal, "dorothy-app://system-settings", false, TrustDomainExternalSandbox},
		{"mounted mcp app by sandbox origin", AppTrustExternal, mcpOrigin, true, TrustDomainMCP},
		{"mounted mcp app detected solely from host-minted sandbox origin", AppTrustExternal, mcpOrigin, false, TrustDomainMCP},
		{"unmounted mcp catalog entry", AppTrustExternal, "", true, TrustDomainMCP},
		{"drifted mcp app on external web origin fails closed", AppTrustExternal, "https://evil.example", true, TrustDomainExternalSandbox},
		{"malformed mcp-app lookalike origin fails closed", AppTrustExternal, "https://mcp-app-nothex1234567890.dorothy.invalid", true, TrustDomainExternalSandbox},
		{"external sandbox https page", AppTrustExternal, "https://www.notion.so/doc", false, TrustDomainExternalSandbox},
		{"unknown empty trust fails closed", AppTrustLevel(""), mcpOrigin, true, TrustDomainExternalSandbox},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveWorkbenchTrustDomain(tc.trust, tc.origin, tc.isMCPApp); got != tc.want {
				t.Fatalf("ResolveWorkbenchTrustDomain(%q, %q, %v) = %q, want %q",
					tc.trust, tc.origin, tc.isMCPApp, got, tc.want)
			}
		})
	}

	// Verify exact dual-theme 3-tier token colors and fallback for unknown domain.
	lightSys := TrustDomainTokensFor(TrustDomainSystem, false)
	assertColorHex(t, "light System fg", lightSys.Foreground, "#2F7D4F")
	assertColorHex(t, "light System bg", lightSys.Background, "#E9F5EE")
	if lightSys.BadgeLabel != "系统 App · 本地可信" {
		t.Errorf("unexpected System badge label: %q", lightSys.BadgeLabel)
	}

	darkSys := TrustDomainTokensFor(TrustDomainSystem, true)
	assertColorHex(t, "dark System fg", darkSys.Foreground, "#5CB883")
	assertColorHex(t, "dark System bg", darkSys.Background, "#182A20")

	lightMCP := TrustDomainTokensFor(TrustDomainMCP, false)
	assertColorHex(t, "light MCP fg", lightMCP.Foreground, "#851B47")
	assertColorHex(t, "light MCP bg", lightMCP.Background, "#F7EAEF")
	assertColorHex(t, "light MCP dot", lightMCP.Dot, "#A83862")

	darkMCP := TrustDomainTokensFor(TrustDomainMCP, true)
	assertColorHex(t, "dark MCP fg", darkMCP.Foreground, "#FFB1C6")
	assertColorHex(t, "dark MCP bg", darkMCP.Background, "#2D1F28")
	assertColorHex(t, "dark MCP dot", darkMCP.Dot, "#E58AAA")

	lightSbx := TrustDomainTokensFor(TrustDomainExternalSandbox, false)
	assertColorHex(t, "light Sandbox fg", lightSbx.Foreground, "#9A5B13")
	assertColorHex(t, "light Sandbox bg", lightSbx.Background, "#FEF6E7")
	assertColorHex(t, "light Sandbox border", lightSbx.Border, "#F2D9A6")
	assertColorHex(t, "light Sandbox banner", lightSbx.BannerBg, "#FEF9EE")

	darkSbx := TrustDomainTokensFor(TrustDomainExternalSandbox, true)
	assertColorHex(t, "dark Sandbox fg", darkSbx.Foreground, "#F0B96B")
	assertColorHex(t, "dark Sandbox bg", darkSbx.Background, "#2D2314")
	assertColorHex(t, "dark Sandbox border", darkSbx.Border, "#594221")
	assertColorHex(t, "dark Sandbox banner", darkSbx.BannerBg, "#261E12")

	// Unknown trust domain must fail closed to External Sandbox palette.
	unknownTok := TrustDomainTokensFor(WorkbenchTrustDomain("bogus"), false)
	if unknownTok.Domain != TrustDomainExternalSandbox || unknownTok.Foreground != lightSbx.Foreground {
		t.Fatalf("unknown trust domain did not fail closed to External Sandbox: %+v", unknownTok)
	}

	// Verify badge text formatting.
	if got := TrustDomainBadgeText(TrustDomainMCP, "GitHub Server"); got != "MCP App · GitHub Server" {
		t.Errorf("TrustDomainBadgeText(MCP, GitHub Server) = %q", got)
	}
	if got := TrustDomainBadgeText(TrustDomainSystem, ""); got != "系统 App · 本地可信" {
		t.Errorf("TrustDomainBadgeText(System, empty) = %q", got)
	}
	if got := TrustDomainBadgeText(TrustDomainExternalSandbox, ""); got != "外部沙箱 · 只读观察" {
		t.Errorf("TrustDomainBadgeText(Sandbox, empty) = %q", got)
	}
}

// TestWorkbenchSelectionAndOfflineTokens verifies bidirectional selection
// accent tokens and calm warm-amber offline Life Loop resilience tokens.
func TestWorkbenchSelectionAndOfflineTokens(t *testing.T) {
	lightSel := SelectionAccentTokensFor(false)
	assertColorHex(t, "light selection bar", lightSel.BarColor, "#A83862")
	assertColorHex(t, "light selection highlight", lightSel.Highlight, "#F7EAEF")
	assertColorHex(t, "light selection badge fg", lightSel.BadgeFg, "#851B47")
	if lightSel.BarWidth != SelectionBarWidth {
		t.Errorf("light selection bar width = %v, want %d", lightSel.BarWidth, SelectionBarWidth)
	}

	darkSel := SelectionAccentTokensFor(true)
	assertColorHex(t, "dark selection bar", darkSel.BarColor, "#E58AAA")
	assertColorHex(t, "dark selection highlight", darkSel.Highlight, "#2D1F28")
	assertColorHex(t, "dark selection badge fg", darkSel.BadgeFg, "#FFB1C6")

	lightOff := OfflineResilienceTokensFor(false)
	assertColorHex(t, "light offline dot", lightOff.Dot, "#9A5B13")
	assertColorHex(t, "light offline banner", lightOff.BannerBg, "#FEF9EE")
	assertColorHex(t, "light offline border", lightOff.BannerBorder, "#F2D9A6")
	assertColorHex(t, "light offline chip", lightOff.ChipBg, "#FEF6E7")

	darkOff := OfflineResilienceTokensFor(true)
	assertColorHex(t, "dark offline dot", darkOff.Dot, "#F0B96B")
	assertColorHex(t, "dark offline banner", darkOff.BannerBg, "#261E12")
	assertColorHex(t, "dark offline border", darkOff.BannerBorder, "#594221")
	assertColorHex(t, "dark offline chip", darkOff.ChipBg, "#2D2314")
}

// TestWorkbenchSwitchPillStateAndRendering verifies the unified high-contrast
// uiSwitchPill across both light and dark themes and interactive toggle state.
func TestWorkbenchSwitchPillStateAndRendering(t *testing.T) {
	for _, tc := range []struct {
		name           string
		p              palette
		wantOnTrack    string
		wantOnHotTrack string
		wantOffTrack   string
		wantOffHot     string
		wantOffKnob    string
		wantOffHotKnob string
		wantOnKnob     string
	}{
		{"light", paletteFor(false), "#A83862", "#8C2B4F", "#8F7D87", "#74636E", "#FFFFFF", "#FFFFFF", "#FFFFFF"},
		{"dark", paletteFor(true), "#E58AAA", "#F0A3BE", "#827385", "#AB99A5", "#FFFFFF", "#161317", "#3F001C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, knob := uiSwitchPillColors(false, false, tc.p)
			assertColorHex(t, "off track", tr, tc.wantOffTrack)
			assertColorHex(t, "off knob", knob, tc.wantOffKnob)

			tr, knob = uiSwitchPillColors(false, true, tc.p)
			assertColorHex(t, "off-hot track", tr, tc.wantOffHot)
			assertColorHex(t, "off-hot knob", knob, tc.wantOffHotKnob)

			tr, knob = uiSwitchPillColors(true, false, tc.p)
			assertColorHex(t, "on track", tr, tc.wantOnTrack)
			assertColorHex(t, "on knob", knob, tc.wantOnKnob)

			tr, knob = uiSwitchPillColors(true, true, tc.p)
			assertColorHex(t, "on-hot track", tr, tc.wantOnHotTrack)
			assertColorHex(t, "on-hot knob", knob, tc.wantOnKnob)

			// Render & toggle standalone uiSwitch through mygo Tester.
			enabled := false
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Background(tc.p.Canvas).Padding(16).Children(func() {
					uiSwitch(c, "allow-auto", "允许自主调用", &enabled, tc.p)
				})
			}, 320, 120)
			tt.Frame()
			if enabled {
				t.Fatalf("expected initial switch state false")
			}
			if err := tt.Click("允许自主调用"); err != nil {
				t.Fatalf("click switch to turn on: %v", err)
			}
			tt.Frame()
			if !enabled {
				t.Fatalf("expected switch state true after first click")
			}
			if err := tt.Click("允许自主调用"); err != nil {
				t.Fatalf("click switch to turn off: %v", err)
			}
			tt.Frame()
			if enabled {
				t.Fatalf("expected switch state false after second click")
			}
		})
	}

	// Partial zero-value palette must still fall back to pure white knob and LineStrong track.
	partial := palette{LineStrong: ui.Hex("#D4C4CB"), Accent: ui.Hex("#A83862")}
	tr, knob := uiSwitchPillColors(false, false, partial)
	assertColorHex(t, "partial off track", tr, "#D4C4CB")
	assertColorHex(t, "partial knob fallback", knob, "#FFFFFF")
}

// TestWorkbenchSharedPrimitivesRender verifies all Stage A shared workbench
// primitives render cleanly in both light and dark modes with expected labels.
func TestWorkbenchSharedPrimitivesRender(t *testing.T) {
	for _, dark := range []bool{false, true} {
		mode := "light"
		if dark {
			mode = "dark"
		}
		t.Run(mode, func(t *testing.T) {
			colors := paletteFor(dark)
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Background(colors.Canvas).Gap(WorkbenchSpaceSM).Children(func() {
					uiTopBarShell(c, "workbench-topbar", colors, func() {
						ui.Text(c, "桃乐丝").FontSize(14).FontWeight(600).TextColor(colors.Text)
						uiTrustDomainBadge(c, TrustDomainSystem, "", colors)
						uiTrustDomainBadge(c, TrustDomainMCP, "GitHub Server", colors)
						uiTrustDomainBadge(c, TrustDomainExternalSandbox, "", colors)
					})
					uiSelectionAccentRow(c, "sel-row", colors, func() {
						ui.Text(c, "internal/core/segments.go").FontSize(12).TextColor(colors.Text)
						uiSelectionReferencedBadge(c, "L42-L58", colors)
					})
					uiOfflineStatusBanner(
						c,
						"offline-banner",
						"当前无可用推理模型，定时提醒与确定性反射照常运行。",
						"已在右侧打开恢复面板",
						colors,
					)
				})
			}, 720, 320)
			tt.Frame()

			for _, want := range []string{
				"桃乐丝",
				"系统 App · 本地可信",
				"MCP App · GitHub Server",
				"外部沙箱 · 只读观察",
				"已引用 L42-L58",
				"当前无可用推理模型，定时提醒与确定性反射照常运行。",
				"已在右侧打开恢复面板",
			} {
				if !tt.HasText(want) {
					t.Errorf("%s render missing expected text %q; got texts=%v", mode, want, tt.Texts())
				}
			}
		})
	}
}

func htmlAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func htmlTextContent(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(b.String())
}

func htmlWalk(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		htmlWalk(c, fn)
	}
}

func htmlHasAncestor(n *html.Node, match func(*html.Node) bool) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if match(p) {
			return true
		}
	}
	return false
}

var (
	cssColonSpaceRe         = regexp.MustCompile(`\s*:\s*`)
	cssCommaSpaceRe         = regexp.MustCompile(`\s*,\s*`)
	cssOpenParenSpaceRe     = regexp.MustCompile(`\(\s+`)
	cssCloseParenSpaceRe    = regexp.MustCompile(`\s+\)`)
	cssSlashSpaceRe         = regexp.MustCompile(`\s*/\s*`)
	cssImportantSpaceRe     = regexp.MustCompile(`\s*!\s*important\b`)
	cssLeadingZeroFloatRe   = regexp.MustCompile(`(^|[^0-9])0\.([0-9]+)`)
	cssReducedMotionMediaRe = regexp.MustCompile(`@media\s*\(\s*prefers-reduced-motion\s*:\s*reduce\s*\)`)
)

func isCSSIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// consumeUnquotedCSSURL detects an unquoted CSS url(...) token starting at index i
// and returns the index of its closing ')' (or len(s)-1 if unterminated).
// Quoted url("...") / url('...') tokens return ok=false so normal quote handling applies.
func consumeUnquotedCSSURL(s string, i int) (int, bool) {
	if i+4 > len(s) || !strings.EqualFold(s[i:i+4], "url(") {
		return 0, false
	}
	if i > 0 && isCSSIdentChar(s[i-1]) {
		return 0, false
	}
	j := i + 4
	for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r' || s[j] == '\f') {
		j++
	}
	if j >= len(s) || s[j] == '\'' || s[j] == '"' {
		return 0, false
	}
	escaped := false
	for ; j < len(s); j++ {
		ch := s[j]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == ')' {
			return j, true
		}
	}
	return len(s) - 1, true
}

func stripCSSComments(css string) string {
	var b strings.Builder
	b.Grow(len(css))
	var inQuote byte
	escaped := false
	for i := 0; i < len(css); i++ {
		ch := css[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if inQuote != 0 {
			b.WriteByte(ch)
			if ch == '\\' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if end, ok := consumeUnquotedCSSURL(css, i); ok {
			b.WriteString(css[i : end+1])
			i = end
			continue
		}
		if ch == '\\' {
			b.WriteByte(ch)
			escaped = true
			continue
		}
		if ch == '\'' || ch == '"' {
			inQuote = ch
			b.WriteByte(ch)
			continue
		}
		if ch == '/' && i+1 < len(css) && css[i+1] == '*' {
			end := strings.Index(css[i+2:], "*/")
			if end == -1 {
				break
			}
			b.WriteByte(' ')
			i += 2 + end + 1
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func splitCSSOutsideDelims(s string, sep byte) []string {
	var parts []string
	var inQuote byte
	escaped := false
	parenDepth := 0
	bracketDepth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote != 0 {
			if ch == '\\' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if end, ok := consumeUnquotedCSSURL(s, i); ok {
			i = end
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'', '"':
			inQuote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		default:
			if ch == sep && parenDepth == 0 && bracketDepth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func findMatchingCSSBrace(s string, openIdx int) int {
	var inQuote byte
	escaped := false
	parenDepth := 0
	braceDepth := 1
	for i := openIdx + 1; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote != 0 {
			if ch == '\\' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if end, ok := consumeUnquotedCSSURL(s, i); ok {
			i = end
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'', '"':
			inQuote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			if parenDepth == 0 {
				braceDepth++
			}
		case '}':
			if parenDepth == 0 {
				braceDepth--
				if braceDepth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func normalizeCSSDeclaration(decl string) string {
	var literals []string
	var skeleton strings.Builder
	skeleton.Grow(len(decl))

	var inQuote byte
	escaped := false
	quoteStart := 0
	for i := 0; i < len(decl); i++ {
		ch := decl[i]
		if inQuote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == inQuote {
				idx := len(literals)
				literals = append(literals, decl[quoteStart:i+1])
				skeleton.WriteString("\x00Q" + strconv.Itoa(idx) + "\x00")
				inQuote = 0
			}
			continue
		}
		if escaped {
			skeleton.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			skeleton.WriteByte(ch)
			escaped = true
			continue
		}
		if ch == '\'' || ch == '"' {
			inQuote = ch
			quoteStart = i
			continue
		}
		if end, ok := consumeUnquotedCSSURL(decl, i); ok {
			idx := len(literals)
			literals = append(literals, decl[i:end+1])
			skeleton.WriteString("\x00Q" + strconv.Itoa(idx) + "\x00")
			i = end
			continue
		}
		skeleton.WriteByte(ch)
	}
	if inQuote != 0 {
		idx := len(literals)
		literals = append(literals, decl[quoteStart:])
		skeleton.WriteString("\x00Q" + strconv.Itoa(idx) + "\x00")
	}

	s := strings.Join(strings.Fields(strings.TrimSpace(skeleton.String())), " ")
	s = cssColonSpaceRe.ReplaceAllString(s, ":")
	s = cssCommaSpaceRe.ReplaceAllString(s, ",")
	s = cssOpenParenSpaceRe.ReplaceAllString(s, "(")
	s = cssCloseParenSpaceRe.ReplaceAllString(s, ")")
	s = cssSlashSpaceRe.ReplaceAllString(s, "/")
	s = cssImportantSpaceRe.ReplaceAllString(s, "!important")
	s = cssLeadingZeroFloatRe.ReplaceAllString(s, "${1}.${2}")

	for idx, lit := range literals {
		s = strings.ReplaceAll(s, "\x00Q"+strconv.Itoa(idx)+"\x00", lit)
	}
	return s
}

func extractCSSReducedMotionMediaBodies(cssLower string) []string {
	cleaned := stripCSSComments(cssLower)
	var bodies []string

	var inQuote byte
	escaped := false
	parenDepth := 0
	bracketDepth := 0
	preludeStart := 0

	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote != 0 {
			if ch == '\\' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if end, ok := consumeUnquotedCSSURL(cleaned, i); ok {
			i = end
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'', '"':
			inQuote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ';', '}':
			if parenDepth == 0 && bracketDepth == 0 {
				preludeStart = i + 1
			}
		case '{':
			if parenDepth != 0 || bracketDepth != 0 {
				continue
			}
			prelude := strings.TrimSpace(cleaned[preludeStart:i])
			closeIdx := findMatchingCSSBrace(cleaned, i)
			if closeIdx == -1 {
				return bodies
			}
			if cssReducedMotionMediaRe.MatchString(prelude) {
				bodies = append(bodies, cleaned[i+1:closeIdx])
				i = closeIdx
				preludeStart = closeIdx + 1
				continue
			}
			if strings.HasPrefix(prelude, "@") {
				// Enter outer grouping at-rules (e.g. @layer, @supports) to locate nested @media blocks.
				preludeStart = i + 1
				continue
			}
			i = closeIdx
			preludeStart = closeIdx + 1
		}
	}
	return bodies
}

func hasCSSReducedMotionMedia(cssLower string) bool {
	return len(extractCSSReducedMotionMediaBodies(cssLower)) > 0
}

func extractCSSRuleDeclarations(cssLower, selector string) [][]string {
	cleaned := stripCSSComments(cssLower)
	targetSelector := strings.Join(strings.Fields(strings.TrimSpace(selector)), " ")
	var blocks [][]string

	var inQuote byte
	escaped := false
	parenDepth := 0
	bracketDepth := 0
	preludeStart := 0

	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote != 0 {
			if ch == '\\' {
				escaped = true
			} else if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if end, ok := consumeUnquotedCSSURL(cleaned, i); ok {
			i = end
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'', '"':
			inQuote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ';', '}':
			if parenDepth == 0 && bracketDepth == 0 {
				preludeStart = i + 1
			}
		case '{':
			if parenDepth != 0 || bracketDepth != 0 {
				continue
			}
			prelude := strings.TrimSpace(cleaned[preludeStart:i])
			if strings.HasPrefix(prelude, "@") {
				// Enter grouping at-rules (e.g. @media, @supports, @layer) so nested rules are scanned.
				preludeStart = i + 1
				continue
			}
			closeIdx := findMatchingCSSBrace(cleaned, i)
			if closeIdx == -1 {
				return blocks
			}
			matched := false
			for _, sel := range splitCSSOutsideDelims(prelude, ',') {
				if strings.Join(strings.Fields(strings.TrimSpace(sel)), " ") == targetSelector {
					matched = true
					break
				}
			}
			if matched {
				parts := splitCSSOutsideDelims(cleaned[i+1:closeIdx], ';')
				decls := make([]string, 0, len(parts))
				for _, p := range parts {
					norm := normalizeCSSDeclaration(p)
					if norm != "" {
						decls = append(decls, norm)
					}
				}
				blocks = append(blocks, decls)
			}
			i = closeIdx
			preludeStart = closeIdx + 1
		}
	}
	return blocks
}

func cssRuleMatchesDeclarations(cssLower, selector string, wantDecls ...string) (bool, [][]string) {
	blocks := extractCSSRuleDeclarations(cssLower, selector)
	if len(blocks) == 0 {
		return false, nil
	}
	normWants := make([]string, len(wantDecls))
	for i, decl := range wantDecls {
		normWants[i] = normalizeCSSDeclaration(decl)
	}
	for _, decls := range blocks {
		allMatch := true
		for _, want := range normWants {
			found := false
			for _, decl := range decls {
				if decl == want {
					found = true
					break
				}
			}
			if !found {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true, blocks
		}
	}
	return false, blocks
}

func assertCSSRuleHasDeclarations(t *testing.T, cssLower, selector string, wantDecls ...string) {
	t.Helper()
	ok, seen := cssRuleMatchesDeclarations(cssLower, selector, wantDecls...)
	if len(seen) == 0 {
		t.Errorf("workbench.css missing selector rule %q", selector)
		return
	}
	if !ok {
		t.Errorf("workbench.css selector %q has no rule block with exact declarations %v (seen=%q)", selector, wantDecls, seen)
	}
}

func cssReducedMotionRuleMatchesDeclarations(cssLower, selector string, wantDecls ...string) (bool, [][]string) {
	bodies := extractCSSReducedMotionMediaBodies(cssLower)
	if len(bodies) == 0 {
		return false, nil
	}
	var allSeen [][]string
	for _, body := range bodies {
		ok, seen := cssRuleMatchesDeclarations(body, selector, wantDecls...)
		allSeen = append(allSeen, seen...)
		if ok {
			return true, allSeen
		}
	}
	return false, allSeen
}

func assertCSSReducedMotionRuleHasDeclarations(t *testing.T, cssLower, selector string, wantDecls ...string) {
	t.Helper()
	if !hasCSSReducedMotionMedia(cssLower) {
		t.Errorf("workbench.css missing @media (prefers-reduced-motion: reduce) block")
		return
	}
	ok, seen := cssReducedMotionRuleMatchesDeclarations(cssLower, selector, wantDecls...)
	if len(seen) == 0 {
		t.Errorf("workbench.css @media (prefers-reduced-motion: reduce) block missing selector rule %q", selector)
		return
	}
	if !ok {
		t.Errorf("workbench.css @media (prefers-reduced-motion: reduce) selector %q has no rule block with exact declarations %v (seen=%q)", selector, wantDecls, seen)
	}
}

func TestCSSRuleAssertionHelpers(t *testing.T) {
	// Rejects descendant selectors while matching rules immediately after '@media(...){'
	// and adjacent minified rules sharing '}' boundaries.
	if ok, _ := cssRuleMatchesDeclarations(`.scope .wb-pulse-limited{animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 2}`, ".wb-pulse-limited", "animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 2"); ok {
		t.Fatalf("descendant selector .scope .wb-pulse-limited should not match")
	}
	if ok, _ := cssRuleMatchesDeclarations(`@media (prefers-reduced-motion:reduce){.wb-pulse-limited{animation:none!important}}`, ".wb-pulse-limited", "animation: none !important"); !ok {
		t.Fatalf("minified rule immediately after @media(...){ should match")
	}
	if ok, _ := cssRuleMatchesDeclarations(`.a{color:red}.wb-target-min{min-width:24px;min-height:24px}.b{color:blue}`, ".wb-target-min", "min-width:24px", "min-height:24px"); !ok {
		t.Fatalf("adjacent minified rules sharing '}' boundary should match")
	}
	// Quote/paren-aware scanning preserves data URIs containing ';', '}', and '/*' without splitting or truncating blocks.
	dataURICSS := `.wb-icon{background-image:url("data:image/svg+xml;charset=utf-8,<svg>/*x*/{}</svg>");min-width:24px}`
	if ok, _ := cssRuleMatchesDeclarations(dataURICSS, ".wb-icon", `background-image:url("data:image/svg+xml;charset=utf-8,<svg>/*x*/{}</svg>")`, "min-width:24px"); !ok {
		t.Fatalf("data URI declaration with ';', '}', and '/*' inside quotes/url() should remain intact")
	}
	// Unquoted url(...) tokens containing '/*', '[', ';', and '}' are preserved without comment stripping or delimiter corruption.
	unquotedURLCSS := `.wb-unquoted{background-image:url(https://example.com/*keep*/[unmatched;a=1);min-width:24px}`
	if ok, _ := cssRuleMatchesDeclarations(unquotedURLCSS, ".wb-unquoted", `background-image:url(https://example.com/*keep*/[unmatched;a=1)`, "min-width:24px"); !ok {
		t.Fatalf("unquoted url(...) containing '/*', '[', and ';' should remain intact")
	}
	// normalizeCSSDeclaration preserves whitespace, '/', ':', ',', and '0.x' inside quotes and unquoted url(...).
	if got := normalizeCSSDeclaration(`content: "a / b : 0.5 ,  c"`); got != `content:"a / b : 0.5 ,  c"` {
		t.Fatalf("quoted string content should not be mutated by normalization, got %q", got)
	}
	if got := normalizeCSSDeclaration(`background-image: url(https://example.com/0.5/a)`); got != `background-image:url(https://example.com/0.5/a)` {
		t.Fatalf("unquoted url(...) content should not be mutated by normalization, got %q", got)
	}
	// Normalizes comma/slash whitespace and leading zeros (0.4 vs .4) without corrupting 10.4.
	if ok, _ := cssRuleMatchesDeclarations(`.wb-pulse-limited { animation: wb-pulse 2s cubic-bezier(0.4, 0, 0.6, 1) 2; }`, ".wb-pulse-limited", "animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 2"); !ok {
		t.Fatalf("expanded cubic-bezier(0.4, 0, 0.6, 1) should match normalized expectation")
	}
	if ok, _ := cssRuleMatchesDeclarations(`.bg-light-switch-off { --tw-bg-opacity: 1; background-color: rgb(143 125 135 / var(--tw-bg-opacity, 1)); }`, ".bg-light-switch-off", "--tw-bg-opacity:1", "background-color:rgb(143 125 135/var(--tw-bg-opacity,1))"); !ok {
		t.Fatalf("expanded rgb(... / var(...)) declaration should match normalized expectation")
	}
	if got := normalizeCSSDeclaration("width: 10.4px"); got != "width:10.4px" {
		t.Fatalf("expected 10.4px to remain intact, got %q", got)
	}
	// Enforces end-of-declaration boundary so iteration count 20/200 or altered alpha does not satisfy exact checks.
	for _, bad := range []string{
		`.wb-pulse-limited{animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 20}`,
		`.wb-pulse-limited{animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 200;}`,
	} {
		if ok, _ := cssRuleMatchesDeclarations(bad, ".wb-pulse-limited", "animation:wb-pulse 2s cubic-bezier(.4,0,.6,1) 2"); ok {
			t.Fatalf("rule %q should not satisfy exact iteration count 2", bad)
		}
	}
	if ok, _ := cssRuleMatchesDeclarations(`.bg-light-switch-off{--tw-bg-opacity:1;background-color:rgb(143 125 135/0.5)}`, ".bg-light-switch-off", "background-color:rgb(143 125 135/var(--tw-bg-opacity,1))"); ok {
		t.Fatalf("altered alpha suffix should not satisfy exact color declaration")
	}
	// Whitespace-tolerant @media (prefers-reduced-motion: reduce) check handles both minified and expanded CSS,
	// binds the rule check to the media block scope, and ignores commented-out or unscoped rules.
	for _, valid := range []string{
		`@media (prefers-reduced-motion:reduce){.wb-pulse-limited{animation:none!important}}`,
		"@media (prefers-reduced-motion: reduce) {\n  .wb-pulse-limited { animation: none !important; }\n}",
		`@media(prefers-reduced-motion:reduce){.wb-pulse-limited{animation:none!important}}`,
	} {
		if !hasCSSReducedMotionMedia(valid) {
			t.Fatalf("expected reduced-motion media check to match %q", valid)
		}
		if ok, _ := cssReducedMotionRuleMatchesDeclarations(valid, ".wb-pulse-limited", "animation:none!important"); !ok {
			t.Fatalf("expected reduced-motion scoped rule check to match %q", valid)
		}
	}
	if hasCSSReducedMotionMedia(`/* @media (prefers-reduced-motion: reduce) { .wb-pulse-limited { animation: none !important; } } */ .wb-pulse-limited{animation:none}`) {
		t.Fatalf("commented-out reduced-motion media query should not match")
	}
	unscopedReducedMotion := `.wb-pulse-limited{animation:none!important}@media (prefers-reduced-motion: reduce){.other{animation:none!important}}`
	if ok, _ := cssReducedMotionRuleMatchesDeclarations(unscopedReducedMotion, ".wb-pulse-limited", "animation:none!important"); ok {
		t.Fatalf("rule outside @media (prefers-reduced-motion: reduce) should not satisfy scoped reduced-motion check")
	}
}

func hasClass(n *html.Node, want string) bool {
	cls, ok := htmlAttr(n, "class")
	if !ok {
		return false
	}
	for _, tok := range strings.Fields(cls) {
		if tok == want {
			return true
		}
	}
	return false
}

// TestDesktopWorkbenchReferenceScreensStaticA11y statically guards the WCAG 2.2 AA
// invariants, precompiled CSS parity, and DOM landmark/tablist structure across
// docs/design/desktop-workbench/.
func TestDesktopWorkbenchReferenceScreensStaticA11y(t *testing.T) {
	workbenchDir := filepath.Join("..", "..", "docs", "design", "desktop-workbench")
	if _, err := os.Stat(workbenchDir); err != nil {
		t.Fatalf("desktop-workbench dir not found: %v", err)
	}

	// 1. Verify tailwind.config.js mirrors both light and dark non-text contrast tokens
	// and scans workbench-a11y.js so dynamic switch classes compile into workbench.css.
	twBytes, err := os.ReadFile(filepath.Join(workbenchDir, "tailwind.config.js"))
	if err != nil {
		t.Fatalf("read tailwind.config.js: %v", err)
	}
	tw := string(twBytes)
	for _, want := range []string{
		`"control-border": "#8F7D87"`,
		`"switch-off": "#8F7D87"`,
		`"control-border": "#827385"`,
		`"switch-off": "#827385"`,
		`"workbench-a11y.js"`,
		`".wb-target-min"`,
		`".wb-pulse-limited"`,
		`prefers-reduced-motion: reduce`,
	} {
		if !strings.Contains(tw, want) {
			t.Errorf("tailwind.config.js missing expected token/rule %q", want)
		}
	}

	// 2. Verify precompiled workbench.css includes selector-scoped target-size, motion,
	// >=3:1 contrast utilities, and dark switch classes referenced by workbench-a11y.js.
	cssBytes, err := os.ReadFile(filepath.Join(workbenchDir, "workbench.css"))
	if err != nil {
		t.Fatalf("read workbench.css: %v", err)
	}
	cssLower := strings.ToLower(string(cssBytes))
	assertCSSRuleHasDeclarations(t, cssLower, ".wb-target-min", "min-width:24px", "min-height:24px")
	assertCSSRuleHasDeclarations(t, cssLower, ".wb-pulse-limited", "animation:wb-pulse 2s cubic-bezier(0.4, 0, 0.6, 1) 2")
	assertCSSReducedMotionRuleHasDeclarations(t, cssLower, ".wb-pulse-limited", "animation:none!important")
	assertCSSRuleHasDeclarations(t, cssLower, ".bg-light-switch-off", "--tw-bg-opacity:1", "background-color:rgb(143 125 135/var(--tw-bg-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".bg-dark-switch-off", "--tw-bg-opacity:1", "background-color:rgb(130 115 133/var(--tw-bg-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".bg-dark-primary", "--tw-bg-opacity:1", "background-color:rgb(229 138 170/var(--tw-bg-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".bg-dark-on-primary", "--tw-bg-opacity:1", "background-color:rgb(63 0 28/var(--tw-bg-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".bg-dark-surface", "--tw-bg-opacity:1", "background-color:rgb(31 26 32/var(--tw-bg-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".border-light-control-border", "--tw-border-opacity:1", "border-color:rgb(143 125 135/var(--tw-border-opacity,1))")
	assertCSSRuleHasDeclarations(t, cssLower, ".border-dark-control-border", "--tw-border-opacity:1", "border-color:rgb(130 115 133/var(--tw-border-opacity,1))")
	for _, forbidden := range []string{"#d4c4cb", "rgb(212 196 203"} {
		if strings.Contains(cssLower, forbidden) {
			t.Errorf("workbench.css still contains legacy low-contrast switch color %q", forbidden)
		}
	}

	// 3. Verify workbench-a11y.js exists and handles tab visual sync, chevrons, and theme-aware switches.
	jsBytes, err := os.ReadFile(filepath.Join(workbenchDir, "workbench-a11y.js"))
	if err != nil {
		t.Fatalf("read workbench-a11y.js: %v", err)
	}
	js := string(jsBytes)
	for _, want := range []string{
		"computeTabStyleClasses",
		"expand_more",
		"chevron_right",
		"bg-dark-switch-off",
		"bg-light-switch-off",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("workbench-a11y.js missing expected interactive sync %q", want)
		}
	}

	// 4. DOM-parsed accessibility checks across all 8 committed reference screens.
	screens := []struct {
		name            string
		isDesktop       bool
		hasDirectoryNav bool
	}{
		{"01-workbench-light-pr-review.html", true, true},
		{"02-workbench-dark-task-board.html", true, true},
		{"03-focus-mode-external-sandbox.html", true, false},
		{"04-mini-butler-460x780.html", false, false},
		{"05-system-memory-agreements.html", true, true},
		{"06-system-reflex-reminders.html", true, true},
		{"07-system-settings-models.html", true, true},
		{"08-offline-lifeloop-recovery.html", true, true},
	}

	for _, sc := range screens {
		t.Run(sc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(workbenchDir, "screens", sc.name))
			if err != nil {
				t.Fatalf("read screen %s: %v", sc.name, err)
			}
			doc, err := html.Parse(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse HTML %s: %v", sc.name, err)
			}

			var (
				hasCSSLink      bool
				hasA11yScript   bool
				hasKeyShortcut  bool
				mainCount       int
				asideMainCount  int
				logStreamCount  int
				dirNavCount     int
				idMap           = map[string]*html.Node{}
				tabs            []*html.Node
				tabpanels       []*html.Node
				switches        []*html.Node
				dirGroupSystem  *html.Node
				settingsPreview *html.Node
			)

			htmlWalk(doc, func(n *html.Node) {
				if n.Type != html.ElementNode {
					return
				}
				if id, ok := htmlAttr(n, "id"); ok && id != "" {
					idMap[id] = n
					if id == "dir-group-system" {
						dirGroupSystem = n
					}
				}
				if cls, ok := htmlAttr(n, "class"); ok {
					for _, tok := range strings.Fields(cls) {
						if tok == "bg-[#D4C4CB]" {
							t.Errorf("%s contains low-contrast bg-[#D4C4CB] class", sc.name)
						}
						if tok == "animate-pulse" {
							t.Errorf("%s contains infinite animate-pulse class", sc.name)
						}
					}
				}
				if ks, ok := htmlAttr(n, "aria-keyshortcuts"); ok && ks == "Meta+K Control+K" {
					hasKeyShortcut = true
				}
				switch n.Data {
				case "link":
					if href, ok := htmlAttr(n, "href"); ok && href == "../workbench.css" {
						hasCSSLink = true
					}
				case "script":
					if src, ok := htmlAttr(n, "src"); ok && src == "../workbench-a11y.js" {
						hasA11yScript = true
					}
				case "main":
					mainCount++
					if sc.isDesktop {
						if label, _ := htmlAttr(n, "aria-label"); label != "活动应用工作区" {
							t.Errorf("%s <main> aria-label = %q, want %q", sc.name, label, "活动应用工作区")
						}
						if htmlHasAncestor(n, func(p *html.Node) bool { return p.Type == html.ElementNode && p.Data == "aside" }) {
							t.Errorf("%s nests <main> inside <aside>", sc.name)
						}
					}
				case "aside":
					if label, _ := htmlAttr(n, "aria-label"); label == "主对话流" {
						asideMainCount++
					}
				case "nav":
					if label, _ := htmlAttr(n, "aria-label"); label == "分类应用目录树" {
						dirNavCount++
						if htmlHasAncestor(n, func(p *html.Node) bool { return p.Type == html.ElementNode && p.Data == "main" }) {
							t.Errorf("%s nests <nav aria-label=\"分类应用目录树\"> inside <main>; must be top-level sibling", sc.name)
						}
					}
				case "section":
					if label, _ := htmlAttr(n, "aria-label"); label == "外观快速预览" {
						settingsPreview = n
					}
				}

				role, _ := htmlAttr(n, "role")
				switch role {
				case "log":
					if label, _ := htmlAttr(n, "aria-label"); label == "对话消息" {
						logStreamCount++
					}
				case "tab":
					tabs = append(tabs, n)
				case "tabpanel":
					tabpanels = append(tabpanels, n)
				case "switch":
					switches = append(switches, n)
				}
			})

			if !hasCSSLink {
				t.Errorf("%s missing precompiled ../workbench.css <link>", sc.name)
			}
			if !hasA11yScript {
				t.Errorf("%s missing offline ../workbench-a11y.js <script>", sc.name)
			}
			if mainCount != 1 {
				t.Errorf("%s <main> count = %d, want 1", sc.name, mainCount)
			}

			for _, sw := range switches {
				label, _ := htmlAttr(sw, "aria-label")
				if !hasClass(sw, "w-10") || !hasClass(sw, "h-6") || !hasClass(sw, "wb-target-min") {
					t.Errorf("%s switch %q must include w-10, h-6, and wb-target-min classes", sc.name, label)
				}
				checked, _ := htmlAttr(sw, "aria-checked")
				switch checked {
				case "true":
					if !hasClass(sw, "bg-light-primary") && !hasClass(sw, "bg-dark-primary") {
						t.Errorf("%s checked switch %q missing bg-light-primary/bg-dark-primary", sc.name, label)
					}
				case "false":
					if !hasClass(sw, "bg-light-switch-off") && !hasClass(sw, "bg-dark-switch-off") {
						t.Errorf("%s unchecked switch %q missing bg-light-switch-off/bg-dark-switch-off", sc.name, label)
					}
				default:
					t.Errorf("%s switch %q has invalid aria-checked=%q", sc.name, label, checked)
				}
			}

			for _, panel := range tabpanels {
				if htmlTextContent(panel) == "" {
					id, _ := htmlAttr(panel, "id")
					t.Errorf("%s role=tabpanel id=%q has empty content", sc.name, id)
				}
			}
			for _, tab := range tabs {
				tabID, _ := htmlAttr(tab, "id")
				ctrlID, _ := htmlAttr(tab, "aria-controls")
				target := idMap[ctrlID]
				if target == nil {
					t.Errorf("%s tab %q aria-controls=%q target not found", sc.name, tabID, ctrlID)
					continue
				}
				if r, _ := htmlAttr(target, "role"); r != "tabpanel" {
					t.Errorf("%s tab %q target %q has role=%q, want tabpanel", sc.name, tabID, ctrlID, r)
				}
				if lbl, _ := htmlAttr(target, "aria-labelledby"); lbl != tabID {
					t.Errorf("%s tabpanel %q aria-labelledby=%q, want %q", sc.name, ctrlID, lbl, tabID)
				}
			}
			if dirGroupSystem != nil && htmlTextContent(dirGroupSystem) == "" {
				t.Errorf("%s dir-group-system container is empty", sc.name)
			}

			if sc.isDesktop {
				if asideMainCount != 1 {
					t.Errorf("%s <aside aria-label=\"主对话流\"> count = %d, want 1", sc.name, asideMainCount)
				}
				if logStreamCount != 1 {
					t.Errorf("%s role=\"log\" aria-label=\"对话消息\" count = %d, want 1", sc.name, logStreamCount)
				}
				if !hasKeyShortcut {
					t.Errorf("%s missing aria-keyshortcuts=\"Meta+K Control+K\"", sc.name)
				}
				if sc.hasDirectoryNav && dirNavCount != 1 {
					t.Errorf("%s <nav aria-label=\"分类应用目录树\"> count = %d, want 1", sc.name, dirNavCount)
				}
			}

			if sc.name == "05-system-memory-agreements.html" {
				dagPanel := idMap["tabpanel-memory-dag"]
				if dagPanel == nil {
					t.Fatalf("05 missing tabpanel-memory-dag")
				}
				dagText := htmlTextContent(dagPanel)
				for _, want := range []string{"Summary Spine", "seg-1219-04", "seg-1220-01", "seg-1220-02"} {
					if !strings.Contains(dagText, want) {
						t.Errorf("05 tabpanel-memory-dag missing %q", want)
					}
				}
			}

			if sc.name == "06-system-reflex-reminders.html" {
				dreamPanel := idMap["tabpanel-reflex-dream"]
				if dreamPanel == nil {
					t.Fatalf("06 missing tabpanel-reflex-dream")
				}
				dreamText := htmlTextContent(dreamPanel)
				for _, want := range []string{"先试跑验证", "批准启用", "暂不采纳"} {
					if !strings.Contains(dreamText, want) {
						t.Errorf("06 tabpanel-reflex-dream missing action %q", want)
					}
				}
				// Ensure no duplicate approval button exists outside tabpanel-reflex-dream.
				htmlWalk(doc, func(n *html.Node) {
					if n.Type == html.ElementNode && n.Data == "button" && strings.Contains(htmlTextContent(n), "批准启用") {
						if !htmlHasAncestor(n, func(p *html.Node) bool { return p == dreamPanel }) {
							t.Errorf("06 批准启用 button must reside inside tabpanel-reflex-dream")
						}
					}
				})
			}

			if sc.name == "07-system-settings-models.html" {
				modelsPanel := idMap["tabpanel-settings-models"]
				if modelsPanel == nil {
					t.Fatalf("07 missing tabpanel-settings-models")
				}
				if strings.Contains(htmlTextContent(modelsPanel), "外观快速预览") {
					t.Errorf("07 外观快速预览 must not be nested inside tabpanel-settings-models")
				}
				if settingsPreview == nil {
					t.Fatalf("07 missing <section aria-label=\"外观快速预览\">")
				}
				if htmlHasAncestor(settingsPreview, func(p *html.Node) bool {
					r, _ := htmlAttr(p, "role")
					return p.Type == html.ElementNode && r == "tabpanel"
				}) {
					t.Errorf("07 <section aria-label=\"外观快速预览\"> must not be nested inside any role=tabpanel")
				}
			}
		})
	}
}

// TestSystemAppBaseStylesReducedMotion verifies embedded WebView stylesheets
// suppress button and .doro-switch transitions under @media (prefers-reduced-motion: reduce)
// (WCAG 2.2 SC 2.3.3 / Technique C39).
func TestSystemAppBaseStylesReducedMotion(t *testing.T) {
	cssLower := strings.ToLower(buildSystemAppBaseStyles())
	if !hasCSSReducedMotionMedia(cssLower) {
		t.Fatalf("system app base styles missing @media (prefers-reduced-motion: reduce) block")
	}
	assertCSSReducedMotionRuleHasDeclarations(t, cssLower, "button", "transition: none")
	assertCSSReducedMotionRuleHasDeclarations(t, cssLower, ".doro-switch", "transition: none")
}

var (
	rootCSSBlockRe = regexp.MustCompile(`(?s):root\s*\{([^}]*)\}`)
	rootCSSDeclRe  = regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	cssVarRefRe    = regexp.MustCompile(`^var\(\s*(--[a-z0-9-]+)\s*\)$`)
)

func parseRenderedCSSHexVars(htmlDoc string) map[string]ui.Color {
	block := rootCSSBlockRe.FindStringSubmatch(htmlDoc)
	if len(block) < 2 {
		return map[string]ui.Color{}
	}
	raw := make(map[string]string)
	for _, m := range rootCSSDeclRe.FindAllStringSubmatch(block[1], -1) {
		raw[m[1]] = strings.TrimSpace(m[2])
	}
	vars := make(map[string]ui.Color)
	for name := range raw {
		if hex, ok := resolveCSSHexVar(name, raw, 0); ok {
			vars[name] = ui.Hex(hex)
		}
	}
	return vars
}

func resolveCSSHexVar(name string, raw map[string]string, depth int) (string, bool) {
	if depth > 8 {
		return "", false
	}
	val, ok := raw[name]
	if !ok {
		return "", false
	}
	if len(val) == 7 && val[0] == '#' {
		isHex := true
		for i := 1; i < 7; i++ {
			c := val[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				isHex = false
				break
			}
		}
		if isHex {
			return val, true
		}
	}
	if m := cssVarRefRe.FindStringSubmatch(val); len(m) == 2 {
		return resolveCSSHexVar(m[1], raw, depth+1)
	}
	return "", false
}

func TestParseRenderedCSSHexVars_ScopedToFirstRootBlock(t *testing.T) {
	doc := `<style>
:root {
  --doro-canvas: #FAF6F7;
  --dv-bg: var(--doro-canvas);
}
.nested { --doro-canvas: #000000; }
</style>
<script>const decoy = "--doro-canvas: #111111;";</script>`
	vars := parseRenderedCSSHexVars(doc)
	want := ui.Hex("#FAF6F7")
	if vars["--doro-canvas"] != want {
		t.Fatalf("--doro-canvas = %v, want %v (must ignore overrides outside first :root)", vars["--doro-canvas"], want)
	}
	if vars["--dv-bg"] != want {
		t.Fatalf("--dv-bg = %v, want %v (must resolve var(--doro-canvas) alias)", vars["--dv-bg"], want)
	}
}

// TestWebViewTemplatesWCAGContrastAndTokens verifies all embedded WebView HTML
// renderers emit shared CSS custom properties from paletteFor(dark), eliminate
// hardcoded #fff text on accent badges/primary buttons, include :focus-visible
// 2px outlines, retain offline CSP headers, and meet WCAG 2.2 AA contrast.
func TestWebViewTemplatesWCAGContrastAndTokens(t *testing.T) {
	sampleCards := []KanbanCard{
		{
			TaskID:       "task-a11y-1",
			Title:        "Contrast Verification Task",
			DisplayPhase: KanbanPhaseInProgress,
		},
	}
	sampleSnap := TaskDeliverableSnapshot{
		TaskID:        "task-a11y-1",
		TaskVersion:   1,
		Title:         "Deliverables Contrast Check",
		Status:        "running",
		StatusLabelZH: "进行中",
	}
	sampleDeepProj := DeepViewComputedProjection{
		GeneratedViewID: "dv-a11y-1",
		SnapshotID:      "snap-1",
		PresentationRev: 1,
		Title:           "DeepView Contrast Check",
		Theme:           "dark",
		FontSize:        14,
	}
	sampleDeepBoot := DeepViewSideBootstrap{
		ViewID:          "view-a11y-1",
		Generation:      1,
		Origin:          "dorothy-app://deepview",
		GeneratedViewID: "dv-a11y-1",
		SnapshotID:      "snap-1",
	}
	sampleSideProj := ViewSnapshotProjection{
		Theme:    "dark",
		FontSize: 14,
		Tasks: []ViewTaskProjection{
			{ID: "task-1", Title: "Side App Badge", Status: "running"},
		},
	}

	renderers := []struct {
		name              string
		render            func(dark bool) string
		requireFocusRules []string
		requireBorderVars []string
		checkSwitch       bool
		checkDeepViewVars bool
	}{
		{
			name: "system_app_settings",
			render: func(dark bool) string {
				return RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{Base: sampleSideProj}, dark)
			},
			requireFocusRules: []string{":focus-visible", "outline: 2px solid var(--doro-focus)"},
			requireBorderVars: []string{"border: 1px solid var(--doro-control-border)"},
			checkSwitch:       true,
		},
		{
			name: "kanban_view",
			render: func(dark bool) string {
				return RenderKanbanHTML(sampleCards, "task-a11y-1", "", dark)
			},
			requireFocusRules: []string{":focus-visible", "outline: 2px solid var(--doro-focus)"},
			requireBorderVars: []string{"border: 1px solid var(--doro-control-border)"},
		},
		{
			name: "kanban_deliverables",
			render: func(dark bool) string {
				return RenderKanbanDeliverablesHTML(sampleSnap, nil, nil, DeliverablesNavigationState{}, dark)
			},
			requireFocusRules: []string{":focus-visible", "outline: 2px solid var(--doro-focus)"},
			requireBorderVars: []string{"border: 1px solid var(--doro-control-border)"},
		},
		{
			name: "deepui_side_app",
			render: func(dark bool) string {
				proj := sampleDeepProj
				if dark {
					proj.Theme = "dark"
				} else {
					proj.Theme = "light"
				}
				return RenderDeepViewSideAppHTML(proj, sampleDeepBoot, dark)
			},
			requireFocusRules: []string{":focus-visible", "outline: 2px solid var(--dv-focus)"},
			requireBorderVars: []string{"border: 1px solid var(--dv-control-border)"},
			checkDeepViewVars: true,
		},
		{
			name: "webview_side_app",
			render: func(dark bool) string {
				return RenderSideAppHTML(SideAppDescriptor{AppID: SampleAppBoardID, Title: "Board"}, sampleSideProj, dark)
			},
			requireFocusRules: []string{":focus-visible", "outline: 2px solid var(--doro-focus)"},
		},
	}

	for _, r := range renderers {
		for _, dark := range []bool{false, true} {
			mode := "light"
			if dark {
				mode = "dark"
			}
			t.Run(r.name+"/"+mode, func(t *testing.T) {
				doc := r.render(dark)
				if !strings.Contains(doc, `http-equiv="Content-Security-Policy"`) || !strings.Contains(doc, `default-src 'none'`) {
					t.Errorf("%s/%s missing strict offline Content-Security-Policy meta tag", r.name, mode)
				}
				if strings.Contains(strings.ToLower(doc), "color: #fff") || strings.Contains(strings.ToLower(doc), "color:#fff") {
					t.Errorf("%s/%s still contains hardcoded color: #fff", r.name, mode)
				}
				for _, want := range r.requireFocusRules {
					if !strings.Contains(doc, want) {
						t.Errorf("%s/%s missing focus rule %q", r.name, mode, want)
					}
				}
				for _, want := range r.requireBorderVars {
					if !strings.Contains(doc, want) {
						t.Errorf("%s/%s missing control border rule %q", r.name, mode, want)
					}
				}

				vars := parseRenderedCSSHexVars(doc)
				requireVar := func(name string) ui.Color {
					t.Helper()
					c, ok := vars[name]
					if !ok {
						t.Fatalf("%s/%s missing CSS custom property %s", r.name, mode, name)
					}
					return c
				}

				canvas := requireVar("--doro-canvas")
				surface := requireVar("--doro-surface")
				surfaceAlt := requireVar("--doro-surface-alt")
				text := requireVar("--doro-text")
				textMuted := requireVar("--doro-text-muted")
				primary := requireVar("--doro-primary")
				onPrimary := requireVar("--doro-on-primary")
				controlBorder := requireVar("--doro-control-border")
				focus := requireVar("--doro-focus")

				textPairs := []struct {
					label  string
					fg, bg ui.Color
				}{
					{"text on canvas", text, canvas},
					{"text on surface", text, surface},
					{"text-muted on surface", textMuted, surface},
					{"on-primary on primary", onPrimary, primary},
				}
				for _, pair := range textPairs {
					if ratio := wcagContrastRatio(pair.fg, pair.bg); ratio < 4.5 {
						t.Errorf("%s/%s %s contrast = %.2f:1, want >= 4.5:1", r.name, mode, pair.label, ratio)
					}
				}

				nonTextPairs := []struct {
					label  string
					fg, bg ui.Color
				}{
					{"focus on canvas", focus, canvas},
					{"focus on surface", focus, surface},
					{"focus on surface-alt", focus, surfaceAlt},
					{"control-border on canvas", controlBorder, canvas},
					{"control-border on surface", controlBorder, surface},
					{"control-border on surface-alt", controlBorder, surfaceAlt},
				}
				if r.checkSwitch {
					swOn := requireVar("--doro-switch-on")
					swOff := requireVar("--doro-switch-off")
					swKnob := requireVar("--doro-switch-knob")
					swKnobOn := requireVar("--doro-switch-knob-on")
					nonTextPairs = append(nonTextPairs,
						struct {
							label  string
							fg, bg ui.Color
						}{"switch-knob on switch-off", swKnob, swOff},
						struct {
							label  string
							fg, bg ui.Color
						}{"switch-knob-on on switch-on", swKnobOn, swOn},
					)
					if !strings.Contains(doc, `.doro-switch[aria-checked="true"] .doro-switch-thumb`) {
						t.Errorf("%s/%s missing checked switch thumb rule", r.name, mode)
					}
				}
				for _, pair := range nonTextPairs {
					if ratio := wcagContrastRatio(pair.fg, pair.bg); ratio < 3.0 {
						t.Errorf("%s/%s %s non-text contrast = %.2f:1, want >= 3.0:1", r.name, mode, pair.label, ratio)
					}
				}

				if r.checkDeepViewVars {
					dvAccent := requireVar("--dv-accent")
					dvOnAccent := requireVar("--dv-on-accent")
					dvAccentSoft := requireVar("--dv-accent-soft")
					dvOnAccentSoft := requireVar("--dv-on-accent-soft")
					dvControlBorder := requireVar("--dv-control-border")
					dvFocus := requireVar("--dv-focus")
					dvBg := requireVar("--dv-bg")
					dvSurface := requireVar("--dv-surface")
					dvSurface2 := requireVar("--dv-surface2")

					if ratio := wcagContrastRatio(dvOnAccent, dvAccent); ratio < 4.5 {
						t.Errorf("%s/%s --dv-on-accent on --dv-accent = %.2f:1, want >= 4.5:1", r.name, mode, ratio)
					}
					if ratio := wcagContrastRatio(dvOnAccentSoft, dvAccentSoft); ratio < 4.5 {
						t.Errorf("%s/%s --dv-on-accent-soft on --dv-accent-soft = %.2f:1, want >= 4.5:1", r.name, mode, ratio)
					}
					for _, bg := range []struct {
						name string
						col  ui.Color
					}{{"bg", dvBg}, {"surface", dvSurface}, {"surface2", dvSurface2}} {
						if ratio := wcagContrastRatio(dvControlBorder, bg.col); ratio < 3.0 {
							t.Errorf("%s/%s --dv-control-border on %s = %.2f:1, want >= 3.0:1", r.name, mode, bg.name, ratio)
						}
						if ratio := wcagContrastRatio(dvFocus, bg.col); ratio < 3.0 {
							t.Errorf("%s/%s --dv-focus on %s = %.2f:1, want >= 3.0:1", r.name, mode, bg.name, ratio)
						}
					}
					if !strings.Contains(doc, `--dv-on-accent: var(--doro-on-primary);`) || !strings.Contains(doc, `--dv-control-border: var(--doro-control-border);`) {
						t.Errorf("%s/%s expected --dv-* tokens to alias --doro-* tokens in :root", r.name, mode)
					}
					if !strings.Contains(doc, `"--doro-on-primary":"#3F001C"`) || !strings.Contains(doc, `"--doro-control-border":"#827385"`) {
						t.Errorf("%s/%s missing synchronized Go dark theme token map in script", r.name, mode)
					}
					if !strings.Contains(doc, `"--doro-on-primary":"#FFFFFF"`) || !strings.Contains(doc, `"--doro-control-border":"#8F7D87"`) {
						t.Errorf("%s/%s missing synchronized Go light theme token map in script", r.name, mode)
					}
				}
			})
		}
	}
}

func TestComposerCardBorderColorContrast(t *testing.T) {
	themes := []struct {
		name   string
		colors palette
	}{
		{"light", lightPalette},
		{"dark", darkPalette},
	}
	states := []struct {
		name     string
		focused  bool
		dragOver bool
		want     func(palette) ui.Color
	}{
		{"default", false, false, func(p palette) ui.Color { return p.ControlBorder }},
		{"focused", true, false, func(p palette) ui.Color { return p.Accent }},
		{"drag_over", false, true, func(p palette) ui.Color { return p.Accent }},
		{"focused_and_drag_over", true, true, func(p palette) ui.Color { return p.Accent }},
	}

	for _, th := range themes {
		for _, st := range states {
			got := composerCardBorderColor(st.focused, st.dragOver, th.colors)
			want := st.want(th.colors)
			if got != want {
				t.Errorf("%s/%s composerCardBorderColor = %v, want %v", th.name, st.name, got, want)
			}
			if got.A != 255 {
				t.Errorf("%s/%s composerCardBorderColor alpha = %d, want opaque 255", th.name, st.name, got.A)
			}
			for _, bg := range []struct {
				name string
				col  ui.Color
			}{
				{"canvas", th.colors.Canvas},
				{"surface", th.colors.Surface},
				{"surface2", th.colors.Surface2},
			} {
				if ratio := wcagContrastRatio(got, bg.col); ratio < 3.0 {
					t.Errorf("%s/%s composer border on %s contrast = %.2f:1, want >= 3.0:1", th.name, st.name, bg.name, ratio)
				}
			}
		}
	}
}
