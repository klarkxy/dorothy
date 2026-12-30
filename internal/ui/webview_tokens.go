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

// deepViewThemeAliases returns the ordered --dv-* CSS custom property aliases
// referencing the shared --doro-* tokens. Because --dv-* resolves through
// --doro-*, runtime theme switches only need to update the single --doro-*
// token map on :root.
func deepViewThemeAliases() []webViewCSSVar {
	return []webViewCSSVar{
		{"--dv-bg", "var(--doro-canvas)"},
		{"--dv-surface", "var(--doro-surface)"},
		{"--dv-surface2", "var(--doro-surface-alt)"},
		{"--dv-fg", "var(--doro-text)"},
		{"--dv-muted", "var(--doro-text-muted)"},
		{"--dv-line", "var(--doro-line)"},
		{"--dv-control-border", "var(--doro-control-border)"},
		{"--dv-accent", "var(--doro-primary)"},
		{"--dv-on-accent", "var(--doro-on-primary)"},
		{"--dv-accent-soft", "var(--doro-soft-accent)"},
		{"--dv-on-accent-soft", "var(--doro-on-soft-accent)"},
		{"--dv-focus", "var(--doro-focus)"},
		{"--dv-warn-bg", "var(--doro-warning-soft)"},
		{"--dv-warn-fg", "var(--doro-warning)"},
		{"--dv-font-size", "var(--doro-font-size)"},
	}
}

// webViewThemeColorTokenMap returns a JSON-serializable map of the shared
// --doro-* color tokens for runtime theme switches in embedded WebViews.
// Font variables (--doro-font-*) are excluded so theme toggles do not overwrite
// user font preferences.
func webViewThemeColorTokenMap(dark bool) map[string]string {
	list := webViewThemeVars(dark, 0, "")
	out := make(map[string]string, len(list))
	for _, v := range list {
		if strings.HasPrefix(v.name, "--doro-font-") {
			continue
		}
		out[v.name] = v.value
	}
	return out
}
