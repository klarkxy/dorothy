package ui

import (
	"strings"

	"github.com/egoist/mygo/ui"
)

// Unified desktop workbench layout geometry constants aligned with
// docs/design/desktop-workbench/DESIGN.md and README.md.
const (
	// TopBarHeight is the shared 48px (h-12) continuous header baseline across
	// all three desktop workbench zones (main conversation, app directory, active app).
	TopBarHeight = 48

	// Reference 3-zone desktop workbench dimensions (1440x900).
	WorkbenchReferenceWidth  = 1440
	WorkbenchReferenceHeight = 900

	// Default expanded 3-pane workbench window dimensions when expanding from compact mode.
	WorkbenchExpandedWidth  = 1280
	WorkbenchExpandedHeight = 840

	// ChatPaneWidth is the expanded left main-conversation column width.
	ChatPaneWidth = 420

	// Collapsible categorized App Directory dimensions (README.md §2).
	CatalogWidth        = 236
	CatalogSearchHeight = 34
	CatalogScopeHeight  = 30
	CatalogRowIndent    = 16

	// Compact single-column mini-butler window & narrow responsive breakpoint.
	CompactWidth     = 460
	CompactHeight    = 780
	NarrowBreakpoint = 760

	// SelectionBarWidth is the continuous 3px rose/sakura-plum left accent bar
	// marking locked bidirectional selections.
	SelectionBarWidth = 3

	// Unified white-dot switch pill geometry (40x24 track, 20px knob, 2px inset;
	// WCAG 2.2 SC 2.5.8 24x24px minimum target size).
	SwitchPillWidth  = 40
	SwitchPillHeight = 24
	SwitchKnobSize   = 20
	SwitchKnobInset  = 2

	// Strict 4px base spacing grid from DESIGN.md.
	WorkbenchSpaceXS  = 4
	WorkbenchSpaceSM  = 8
	WorkbenchSpaceMD  = 12
	WorkbenchSpaceLG  = 16
	WorkbenchSpaceXL  = 20
	WorkbenchSpace2XL = 24
	WorkbenchSpace3XL = 32

	// Canonical desktop corner radii from DESIGN.md.
	WorkbenchRadiusSM      = 6
	WorkbenchRadiusDefault = 8
	WorkbenchRadiusMD      = 12
	WorkbenchRadiusLG      = 16
	WorkbenchRadiusFull    = 9999
)

// WorkbenchTrustDomain identifies Dorothy's 3 visual & security trust boundaries
// (DESIGN.md / README.md §2.4):
//   - TrustDomainSystem: built-in local trusted apps (Emerald Green)
//   - TrustDomainMCP: verified MCP server views (Rose-Berry / Sakura-Plum)
//   - TrustDomainExternalSandbox: sandboxed external web apps (Warm Amber)
type WorkbenchTrustDomain string

const (
	TrustDomainSystem          WorkbenchTrustDomain = "system"
	TrustDomainMCP             WorkbenchTrustDomain = "mcp"
	TrustDomainExternalSandbox WorkbenchTrustDomain = "external_sandbox"
)

// TrustDomainTokens holds resolved dual-theme visual tokens and canonical
// Simplified Chinese labels for one of the 3 trust tiers.
type TrustDomainTokens struct {
	Domain       WorkbenchTrustDomain
	Label        string   // Short tier label: "系统 App" | "MCP App" | "外部沙箱"
	BadgeLabel   string   // Default full badge label
	Foreground   ui.Color // Badge text / icon foreground
	Background   ui.Color // Badge pill background
	Border       ui.Color // Badge border (WarningLine for sandbox, Transparent otherwise)
	Dot          ui.Color // Catalog status indicator dot
	BannerBg     ui.Color // Safety/status strip background
	BannerBorder ui.Color // Safety/status strip border
}

// SelectionAccentTokens captures the bidirectional selection visual language
// (3px rose/sakura-plum left accent bar + soft-accent highlight + "已引用" badge).
type SelectionAccentTokens struct {
	BarColor   ui.Color
	BarWidth   float32
	Highlight  ui.Color
	BadgeBg    ui.Color
	BadgeFg    ui.Color
	ChipBorder ui.Color
}

// OfflineResilienceTokens captures the calm warm-amber Life Loop palette used
// when no inference model is available (D97, screen 08).
type OfflineResilienceTokens struct {
	Dot          ui.Color
	Text         ui.Color
	BannerBg     ui.Color
	BannerBorder ui.Color
	ChipBg       ui.Color
	ChipBorder   ui.Color
}

// isMCPAppSandboxOrigin reports whether origin matches the host-minted
// non-routable RFC-2606 origin format produced by MCPAppSandboxOrigin.
func isMCPAppSandboxOrigin(origin string) bool {
	norm, ok := NormalizeOrigin(origin)
	if !ok {
		return false
	}
	const prefix = "https://mcp-app-"
	const suffix = ".dorothy.invalid"
	if !strings.HasPrefix(norm, prefix) || !strings.HasSuffix(norm, suffix) {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(norm, prefix), suffix)
	if len(id) != 16 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

// ResolveWorkbenchTrustDomain maps a host-assigned AppTrustLevel, normalized
// view origin, and MCP App marker onto Dorothy's 3-tier visual trust domain.
//
// Fail-closed security invariants (V2-44, Issue #90):
//   - TrustDomainSystem requires BOTH trust == AppTrustSystem AND a normalized
//     "dorothy-app://" origin; an external or malformed origin can never claim
//     system trust.
//   - TrustDomainMCP requires trust == AppTrustExternal AND either a host-minted
//     MCPAppSandboxOrigin ("https://mcp-app-<16hex>.dorothy.invalid") or an
//     unmounted MCP catalog entry (isMCPApp && empty origin). If an MCP view
//     drifts to a non-sandbox origin, it downgrades fail-closed to
//     TrustDomainExternalSandbox.
//   - All other inputs default fail-closed to TrustDomainExternalSandbox.
func ResolveWorkbenchTrustDomain(trust AppTrustLevel, origin string, isMCPApp bool) WorkbenchTrustDomain {
	trimmed := strings.TrimSpace(origin)
	normOrigin, validOrigin := NormalizeOrigin(trimmed)

	if trust == AppTrustSystem {
		if validOrigin && strings.HasPrefix(normOrigin, "dorothy-app://") {
			return TrustDomainSystem
		}
		return TrustDomainExternalSandbox
	}
	if trust != AppTrustExternal {
		return TrustDomainExternalSandbox
	}
	if validOrigin && isMCPAppSandboxOrigin(normOrigin) {
		return TrustDomainMCP
	}
	if trimmed == "" && isMCPApp {
		return TrustDomainMCP
	}
	return TrustDomainExternalSandbox
}

// TrustDomainTokensFor returns the exact DESIGN.md light or dark tokens for the
// given trust domain. Unknown domains fall back fail-closed to External Sandbox.
func TrustDomainTokensFor(domain WorkbenchTrustDomain, dark bool) TrustDomainTokens {
	return trustDomainTokensForPalette(domain, paletteFor(dark))
}

func trustDomainTokensForPalette(domain WorkbenchTrustDomain, colors palette) TrustDomainTokens {
	switch domain {
	case TrustDomainSystem:
		return TrustDomainTokens{
			Domain:       TrustDomainSystem,
			Label:        "系统 App",
			BadgeLabel:   "系统 App · 本地可信",
			Foreground:   colors.Success,
			Background:   colors.SuccessSoft,
			Border:       ui.Transparent,
			Dot:          colors.Success,
			BannerBg:     colors.SuccessSoft,
			BannerBorder: colors.Line,
		}
	case TrustDomainMCP:
		return TrustDomainTokens{
			Domain:       TrustDomainMCP,
			Label:        "MCP App",
			BadgeLabel:   "MCP App",
			Foreground:   colors.OnAccentSoft,
			Background:   colors.AccentSoft,
			Border:       ui.Transparent,
			Dot:          colors.Accent,
			BannerBg:     colors.AccentSoft,
			BannerBorder: colors.Line,
		}
	default:
		return TrustDomainTokens{
			Domain:       TrustDomainExternalSandbox,
			Label:        "外部沙箱",
			BadgeLabel:   "外部沙箱 · 只读观察",
			Foreground:   colors.Warning,
			Background:   colors.WarningSoft,
			Border:       colors.WarningLine,
			Dot:          colors.Warning,
			BannerBg:     colors.WarningBanner,
			BannerBorder: colors.WarningLine,
		}
	}
}

// TrustDomainBadgeText formats the canonical trust pill label with an optional
// qualifier (e.g. MCP server name "GitHub Server" -> "MCP App · GitHub Server").
func TrustDomainBadgeText(domain WorkbenchTrustDomain, detail string) string {
	d := strings.TrimSpace(detail)
	switch domain {
	case TrustDomainSystem:
		if d != "" {
			return "系统 App · " + d
		}
		return "系统 App · 本地可信"
	case TrustDomainMCP:
		if d != "" {
			return "MCP App · " + d
		}
		return "MCP App"
	default:
		if d != "" {
			return "外部沙箱 · " + d
		}
		return "外部沙箱 · 只读观察"
	}
}

// SelectionAccentTokensFor returns the dual-theme bidirectional selection tokens.
func SelectionAccentTokensFor(dark bool) SelectionAccentTokens {
	return selectionAccentTokensForPalette(paletteFor(dark))
}

func selectionAccentTokensForPalette(colors palette) SelectionAccentTokens {
	bar := colors.SelectionBar
	if bar.A == 0 {
		bar = colors.Accent
	}
	return SelectionAccentTokens{
		BarColor:   bar,
		BarWidth:   SelectionBarWidth,
		Highlight:  colors.AccentSoft,
		BadgeBg:    colors.AccentSoft,
		BadgeFg:    colors.OnAccentSoft,
		ChipBorder: colors.Line,
	}
}

// OfflineResilienceTokensFor returns the dual-theme calm warm-amber offline
// Life Loop tokens (D97).
func OfflineResilienceTokensFor(dark bool) OfflineResilienceTokens {
	return offlineResilienceTokensForPalette(paletteFor(dark))
}

func offlineResilienceTokensForPalette(colors palette) OfflineResilienceTokens {
	return OfflineResilienceTokens{
		Dot:          colors.Warning,
		Text:         colors.Warning,
		BannerBg:     colors.WarningBanner,
		BannerBorder: colors.WarningLine,
		ChipBg:       colors.WarningSoft,
		ChipBorder:   colors.WarningLine,
	}
}
