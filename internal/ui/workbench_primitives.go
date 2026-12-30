package ui

import (
	"strings"

	"github.com/egoist/mygo/ui"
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

type inlineBannerTone uint8

const (
	inlineBannerStatus inlineBannerTone = iota
	inlineBannerAlert
)

// uiLiveStatusRegion mounts a persistent zero-size keyed ui.RoleStatus live region
// at a stable tree position so mygo announces polite status updates on first
// appearance as well as subsequent changes (WCAG 2.2 SC 4.1.3 / ARIA22).
func uiLiveStatusRegion(c *ui.Context, key, label string) ui.Element {
	box := ui.Box(c.Key(key + "-live")).
		Size(0, 0).
		Shrink(0).
		Role(ui.RoleStatus)
	if trimmed := strings.TrimSpace(label); trimmed != "" {
		box.Label(trimmed)
	}
	return box
}

// uiInlineBanner renders a keyed inline banner container. For alert banners
// (inlineBannerAlert), only messageContent is placed inside the ui.RoleAlert
// live region (WCAG 2.2 SC 4.1.3 / ARIA19) while actions stay outside so button
// labels never pollute screen-reader announcements. For status banners
// (inlineBannerStatus), callers pair it with a persistently mounted
// uiLiveStatusRegion so first-appearance announcements work without mixing
// interactive buttons into the live region. It never moves keyboard focus.
func uiInlineBanner(c *ui.Context, key string, tone inlineBannerTone, label string, colors palette, messageContent func(), actions func()) ui.Element {
	row := ui.Row(c.Key(key)).
		FillWidth().
		Gap(10)
	if tone == inlineBannerAlert {
		row.AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Padding(8, 12).
			Radius(10).
			Background(colors.DangerSoft).
			Border(1, colors.Danger.Alpha(0.18))
	} else {
		row.AlignItems(ui.Start).
			Padding(10, 12).
			Radius(12).
			Background(colors.AccentSoft)
	}
	row.Children(func() {
		if tone == inlineBannerAlert {
			msg := ui.Box(c.Key(key + "-live")).
				Grow(1).
				MinWidth(0).
				Role(ui.RoleAlert)
			if trimmed := strings.TrimSpace(label); trimmed != "" {
				msg.Label(trimmed)
			}
			if messageContent != nil {
				msg.Children(messageContent)
			}
		} else if messageContent != nil {
			messageContent()
		}
		if actions != nil {
			actions()
		}
	})
	return row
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
