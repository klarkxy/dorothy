package ui

import (
	"fmt"
	"strings"

	"dorothy/internal/model"
)

type webViewCSSVar struct {
	name  string
	value string
}

// webViewThemeVars returns the ordered list of shared --doro-* CSS custom
// properties derived solely from paletteFor(dark) and the workbench token
// helpers. All embedded WebView renderers consume this single source of truth
// so light and dark themes stay WCAG 2.2 Level AA compliant without token drift.
func webViewThemeVars(dark bool, fontSize int, fontFamily string) []webViewCSSVar {
	p := paletteFor(dark)
	sysTok := trustDomainTokensForPalette(TrustDomainSystem, p)
	mcpTok := trustDomainTokensForPalette(TrustDomainMCP, p)
	sbxTok := trustDomainTokensForPalette(TrustDomainExternalSandbox, p)
	selTok := selectionAccentTokensForPalette(p)
	offTok := offlineResilienceTokensForPalette(p)
	swOffTrack, swOffKnob := uiSwitchPillColors(false, false, p)
	swOnTrack, swOnKnob := uiSwitchPillColors(true, false, p)

	fs := model.ClampFontSize(fontSize)
	if fs <= 0 {
		fs = model.DefaultFontSize
	}
	fontStack := resolveChatFontStack(fontFamily)

	return []webViewCSSVar{
		{"--doro-canvas", colorToCSS(p.Canvas)},
		{"--doro-surface", colorToCSS(p.Surface)},
		{"--doro-surface-alt", colorToCSS(p.Surface2)},
		{"--doro-line", colorToCSS(p.Line)},
		{"--doro-line-strong", colorToCSS(p.LineStrong)},
		{"--doro-control-border", colorToCSS(p.ControlBorder)},
		{"--doro-focus", colorToCSS(p.Accent)},
		{"--doro-text", colorToCSS(p.Text)},
		{"--doro-text-muted", colorToCSS(p.Text2)},
		{"--doro-text-subtle", colorToCSS(p.Text3)},
		{"--doro-primary", colorToCSS(p.Accent)},
		{"--doro-primary-hover", colorToCSS(p.AccentHover)},
		{"--doro-on-primary", colorToCSS(p.OnAccent)},
		{"--doro-soft-accent", colorToCSS(p.AccentSoft)},
		{"--doro-on-soft-accent", colorToCSS(p.OnAccentSoft)},
		{"--doro-success", colorToCSS(p.Success)},
		{"--doro-on-success", colorToCSS(p.OnSuccess)},
		{"--doro-success-soft", colorToCSS(p.SuccessSoft)},
		{"--doro-warning", colorToCSS(p.Warning)},
		{"--doro-warning-soft", colorToCSS(p.WarningSoft)},
		{"--doro-warning-banner", colorToCSS(p.WarningBanner)},
		{"--doro-warning-line", colorToCSS(p.WarningLine)},
		{"--doro-danger", colorToCSS(p.Danger)},
		{"--doro-on-danger", colorToCSS(p.OnDanger)},
		{"--doro-danger-soft", colorToCSS(p.DangerSoft)},
		{"--doro-trust-system-fg", colorToCSS(sysTok.Foreground)},
		{"--doro-trust-system-bg", colorToCSS(sysTok.Background)},
		{"--doro-trust-mcp-fg", colorToCSS(mcpTok.Foreground)},
		{"--doro-trust-mcp-bg", colorToCSS(mcpTok.Background)},
		{"--doro-trust-sandbox-fg", colorToCSS(sbxTok.Foreground)},
		{"--doro-trust-sandbox-bg", colorToCSS(sbxTok.Background)},
		{"--doro-trust-sandbox-line", colorToCSS(sbxTok.Border)},
		{"--doro-trust-sandbox-banner", colorToCSS(sbxTok.BannerBg)},
		{"--doro-selection-bar", colorToCSS(selTok.BarColor)},
		{"--doro-offline-fg", colorToCSS(offTok.Text)},
		{"--doro-offline-banner", colorToCSS(offTok.BannerBg)},
		{"--doro-offline-line", colorToCSS(offTok.BannerBorder)},
		{"--doro-offline-chip", colorToCSS(offTok.ChipBg)},
		{"--doro-switch-on", colorToCSS(swOnTrack)},
		{"--doro-switch-off", colorToCSS(swOffTrack)},
		{"--doro-switch-knob", colorToCSS(swOffKnob)},
		{"--doro-switch-knob-on", colorToCSS(swOnKnob)},
		{"--doro-font-size", fmt.Sprintf("%dpx", fs)},
		{"--doro-font-ui", fontStack},
		{"--doro-font-display", fontDisplay},
		{"--doro-font-mono", fontMono},
	}
}

// buildWebViewThemeVars formats the shared :root { ... } CSS custom property
// block derived from paletteFor(dark), optionally appending view-specific
// variable aliases (such as --dv-* for DeepUI side apps).
func buildWebViewThemeVars(dark bool, fontSize int, fontFamily string, extra ...webViewCSSVar) string {
	vars := webViewThemeVars(dark, fontSize, fontFamily)
	var b strings.Builder
	b.WriteString(":root {\n")
	for _, v := range vars {
		fmt.Fprintf(&b, "  %s: %s;\n", v.name, v.value)
	}
	for _, v := range extra {
		fmt.Fprintf(&b, "  %s: %s;\n", v.name, v.value)
	}
	b.WriteString("}")
	return b.String()
}

// deepViewThemeTokenList returns the ordered --dv-* CSS custom properties
// derived from paletteFor(dark) for DeepUI side WebViews.
func deepViewThemeTokenList(dark bool) []webViewCSSVar {
	p := paletteFor(dark)
	return []webViewCSSVar{
		{"--dv-bg", colorToCSS(p.Canvas)},
		{"--dv-surface", colorToCSS(p.Surface)},
		{"--dv-surface2", colorToCSS(p.Surface2)},
		{"--dv-fg", colorToCSS(p.Text)},
		{"--dv-muted", colorToCSS(p.Text2)},
		{"--dv-line", colorToCSS(p.Line)},
		{"--dv-control-border", colorToCSS(p.ControlBorder)},
		{"--dv-accent", colorToCSS(p.Accent)},
		{"--dv-on-accent", colorToCSS(p.OnAccent)},
		{"--dv-accent-soft", colorToCSS(p.AccentSoft)},
		{"--dv-on-accent-soft", colorToCSS(p.OnAccentSoft)},
		{"--dv-focus", colorToCSS(p.Accent)},
		{"--dv-warn-bg", colorToCSS(p.WarningSoft)},
		{"--dv-warn-fg", colorToCSS(p.Warning)},
	}
}

// deepViewThemeTokenMap returns a JSON-serializable map of --dv-* tokens for
// runtime theme switches in DeepUI side WebViews.
func deepViewThemeTokenMap(dark bool) map[string]string {
	list := deepViewThemeTokenList(dark)
	out := make(map[string]string, len(list))
	for _, v := range list {
		out[v.name] = v.value
	}
	return out
}
