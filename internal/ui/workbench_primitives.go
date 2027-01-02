package ui

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

// uiTopBarShell renders a shared 48px (TopBarHeight) continuous header baseline
// used across the 3-zone desktop workbench.
func uiTopBarShell(c *ui.Context, key string, colors palette, content func()) ui.Element {
	row := ui.Row(c.Key(key)).
		FillWidth().
		Height(TopBarHeight).
		Background(colors.Surface).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Line).
		PaddingX(WorkbenchSpaceMD).
		Gap(WorkbenchSpaceSM).
		AlignItems(ui.Center).
		Shrink(0)
	if content != nil {
		row.Children(content)
	}
	return row
}

type trustBadgeDisplayMode int

const (
	trustBadgeFull trustBadgeDisplayMode = iota
	trustBadgeShort
	trustBadgeDot
)

// uiTrustDomainBadge renders a rounded-full 3-tier trust badge aligned with
// DESIGN.md (System App emerald, MCP App rose-purple, External Sandbox warm amber).
func uiTrustDomainBadge(c *ui.Context, domain WorkbenchTrustDomain, detail string, colors palette) ui.Element {
	return uiTrustDomainBadgeAdaptive(c, domain, detail, trustBadgeFull, colors)
}

// uiTrustDomainBadgeAdaptive renders the 3-tier trust badge in full, short, or
// dot-only form so narrow active-app headers never overflow onto toolbar controls
// while always preserving the full trust text in its accessible label and tooltip.
func uiTrustDomainBadgeAdaptive(c *ui.Context, domain WorkbenchTrustDomain, detail string, mode trustBadgeDisplayMode, colors palette) ui.Element {
	tok := trustDomainTokensForPalette(domain, colors)
	fullText := TrustDomainBadgeText(domain, detail)
	if mode == trustBadgeDot {
		dotBox := ui.Box(c).
			Size(16, 16).
			Center().
			Role(ui.RoleStatus).
			Label(fullText).
			Tooltip(fullText).
			Shrink(0)
		dotBox.Children(func() {
			uiDot(c, tok.Dot, 8)
		})
		return dotBox
	}
	displayText := fullText
	if mode == trustBadgeShort {
		displayText = tok.Label
	}
	pill := ui.Row(c).
		Padding(2, WorkbenchSpaceSM).
		Gap(WorkbenchSpaceXS).
		AlignItems(ui.Center).
		Radius(WorkbenchRadiusFull).
		Background(tok.Background).
		Role(ui.RoleStatus).
		Label(fullText).
		Tooltip(fullText).
		Shrink(0)
	if tok.Border.A > 0 {
		pill.Border(1, tok.Border)
	}
	pill.Children(func() {
		ui.Text(c, displayText).
			FontSize(11).
			FontWeight(500).
			TextColor(tok.Foreground).
			NoWrap()
	})
	return pill
}

// deepViewSideBadgeLabels returns the short and full header badge labels for an
// expanded DeepUI generated view panel.
func deepViewSideBadgeLabels(trust model.GeneratedViewTrustLevel) (shortLabel, fullLabel string) {
	shortLabel = "生成视图"
	switch trust {
	case model.ViewTrustHostVerified:
		return shortLabel, "生成视图 · 动态刷新"
	case model.ViewTrustDegraded:
		return shortLabel, "生成视图 · 降级只读"
	default:
		return shortLabel, "生成视图 · 静态快照"
	}
}

// uiDeepViewBadgeAdaptive renders the active-app header badge for an expanded
// DeepUI generated view so it is clearly distinguished from built-in System Apps.
func uiDeepViewBadgeAdaptive(c *ui.Context, trust model.GeneratedViewTrustLevel, mode trustBadgeDisplayMode, colors palette) ui.Element {
	shortText, fullText := deepViewSideBadgeLabels(trust)
	var fg, bg, border, dot ui.Color
	switch trust {
	case model.ViewTrustHostVerified:
		fg = colors.Success
		bg = colors.SuccessSoft
		dot = colors.Success
	case model.ViewTrustDegraded:
		fg = colors.Warning
		bg = colors.WarningSoft
		border = colors.WarningLine
		dot = colors.Warning
	default:
		fg = colors.Text2
		bg = colors.Surface2
		border = colors.Line
		dot = colors.Text3
	}
	if mode == trustBadgeDot {
		dotBox := ui.Box(c).
			Size(16, 16).
			Center().
			Role(ui.RoleStatus).
			Label(fullText).
			Tooltip(fullText).
			Shrink(0)
		dotBox.Children(func() {
			uiDot(c, dot, 8)
		})
		return dotBox
	}
	displayText := fullText
	if mode == trustBadgeShort {
		displayText = shortText
	}
	pill := ui.Row(c).
		Padding(2, WorkbenchSpaceSM).
		Gap(WorkbenchSpaceXS).
		AlignItems(ui.Center).
		Radius(WorkbenchRadiusFull).
		Background(bg).
		Role(ui.RoleStatus).
		Label(fullText).
		Tooltip(fullText).
		Shrink(0)
	if border.A > 0 {
		pill.Border(1, border)
	}
	pill.Children(func() {
		ui.Text(c, displayText).
			FontSize(11).
			FontWeight(500).
			TextColor(fg).
			NoWrap()
	})
	return pill
}

// uiSelectionReferencedBadge renders the canonical bidirectional selection chip
// ("已引用" or "已引用 <refLabel>") using the soft-accent / on-soft-accent pair.
func uiSelectionReferencedBadge(c *ui.Context, refLabel string, colors palette) ui.Element {
	tok := selectionAccentTokensForPalette(colors)
	text := "已引用"
	if trimmed := strings.TrimSpace(refLabel); trimmed != "" {
		text = "已引用 " + trimmed
	}
	return ui.Row(c).
		Padding(2, WorkbenchSpaceSM).
		AlignItems(ui.Center).
		Radius(WorkbenchRadiusFull).
		Background(tok.BadgeBg).
		Role(ui.RoleStatus).
		Label(text).
		Shrink(0).
		Children(func() {
			ui.Text(c, text).
				FontSize(11).
				FontWeight(500).
				TextColor(tok.BadgeFg).
				NoWrap()
		})
}

// uiSelectionAccentRow wraps content with the continuous 3px rose/sakura-plum
// left accent bar and soft-accent background marking a locked selection.
func uiSelectionAccentRow(c *ui.Context, key string, colors palette, content func()) ui.Element {
	tok := selectionAccentTokensForPalette(colors)
	row := ui.Row(c.Key(key)).
		FillWidth().
		Background(tok.Highlight).
		BorderWidth(0, 0, 0, tok.BarWidth).
		BorderColor(tok.BarColor).
		Radius(WorkbenchRadiusSM).
		Padding(WorkbenchSpaceXS, WorkbenchSpaceSM).
		AlignItems(ui.Center)
	if content != nil {
		row.Children(content)
	}
	return row
}

// uiOfflineStatusBanner renders the calm warm-amber offline Life Loop banner
// (D97 / screen 08) without panic red styling.
func uiOfflineStatusBanner(c *ui.Context, key, message, badgeText string, colors palette) ui.Element {
	tok := offlineResilienceTokensForPalette(colors)
	card := ui.Column(c.Key(key)).
		FillWidth().
		Background(tok.BannerBg).
		Border(1, tok.BannerBorder).
		Radius(WorkbenchRadiusMD).
		Padding(WorkbenchSpaceSM, WorkbenchSpaceMD).
		Gap(WorkbenchSpaceXS).
		Role(ui.RoleStatus).
		Label(strings.TrimSpace(message))
	card.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(WorkbenchSpaceSM).Children(func() {
			uiDot(c, tok.Dot, 8)
			ui.Text(c, message).
				FontSize(12.5).
				LineHeight(1.5).
				TextColor(tok.Text).
				Grow(1)
		})
		if trimmedBadge := strings.TrimSpace(badgeText); trimmedBadge != "" {
			ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
				ui.Row(c).
					Padding(2, WorkbenchSpaceSM).
					Radius(WorkbenchRadiusFull).
					Background(tok.ChipBg).
					Border(1, tok.ChipBorder).
					Shrink(0).
					Children(func() {
						ui.Text(c, trimmedBadge).
							FontSize(11).
							FontWeight(500).
							TextColor(tok.Text).
							NoWrap()
					})
			})
		}
	})
	return card
}

type modalOverlayPlacement int

const (
	modalPlacementCenter modalOverlayPlacement = iota
	modalPlacementTopRightBelowTopBar
)

type modalOverlayOptions struct {
	ScrimKey              string
	Placement             modalOverlayPlacement
	DismissOnOutsideClick bool
	StylePanel            func(panel ui.Element)
}

// uiModalOverlay renders a modal dialog or drawer inside ui.Overlay with a
// Modal() backdrop so mygo/ui traps Tab focus, suspends background shortcuts,
// marks background nodes inert for assistive technology, and restores focus on
// close. Every caller must supply a dialog key, an explicit dialog role
// (ui.RoleDialog or ui.RoleAlertDialog), a non-empty accessible label, and a
// dismissal callback.
func uiModalOverlay(
	c *ui.Context,
	colors palette,
	dialogKey string,
	role ui.Role,
	label string,
	onDismiss func(),
	opts modalOverlayOptions,
	content func(),
) {
	if role != ui.RoleDialog && role != ui.RoleAlertDialog {
		role = ui.RoleDialog
	}
	scrimKey := strings.TrimSpace(opts.ScrimKey)
	if scrimKey == "" {
		scrimKey = dialogKey + "-scrim"
	}
	accessibleLabel := strings.TrimSpace(label)

	ui.Overlay(c, func() {
		scrim := ui.Column(c.Key(scrimKey)).
			Absolute().
			Left(0).
			Right(0).
			Bottom(0).
			Background(colors.Scrim).
			Modal()
		switch opts.Placement {
		case modalPlacementTopRightBelowTopBar:
			scrim.Top(TopBarHeight).
				AlignItems(ui.End).
				Justify(ui.Start).
				Padding(6, 12, 12, 12)
		default:
			scrim.Top(0).
				Center().
				Padding(12)
		}

		scrim.Children(func() {
			panel := ui.Column(c.Key(dialogKey)).
				Role(role).
				Label(accessibleLabel)
			if opts.StylePanel != nil {
				opts.StylePanel(panel)
			}
			if content != nil {
				panel.Children(content)
			}

			dismiss := scrim.OverlayShortcut(0, ui.KeyEscape)
			if !dismiss && opts.DismissOnOutsideClick {
				dismiss = panel.PressedOutside()
			}
			if dismiss && onDismiss != nil {
				onDismiss()
			}
		})
	})
}
