package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

// WorkbenchLayoutMode describes the active desktop workbench frame geometry
// (README.md §2, Issue #90 Stage B).
type WorkbenchLayoutMode string

const (
	LayoutModeCompactSingleColumn WorkbenchLayoutMode = "compact_single_column"
	LayoutModeExpandedThreePane   WorkbenchLayoutMode = "expanded_three_pane"
	LayoutModeFocusCollapsed      WorkbenchLayoutMode = "focus_collapsed"
	LayoutModeNarrowOverlay       WorkbenchLayoutMode = "narrow_overlay"
)

// ResolveWorkbenchLayoutMode determines the exact desktop workbench shell mode
// from viewport width and live SidebarManager state.
func ResolveWorkbenchLayoutMode(winW float32, hasSidePanel, narrowShowingSide, catalogCollapsed bool) WorkbenchLayoutMode {
	if !hasSidePanel {
		return LayoutModeCompactSingleColumn
	}
	if winW < NarrowBreakpoint {
		if narrowShowingSide {
			return LayoutModeNarrowOverlay
		}
		return LayoutModeCompactSingleColumn
	}
	if catalogCollapsed {
		return LayoutModeFocusCollapsed
	}
	return LayoutModeExpandedThreePane
}

// ComputeWorkbenchColumnWidths computes non-overlapping chat and catalog column
// widths while keeping the active App panel >= 260px wide across all >=760px
// breakpoints (e.g. 262px at 760px, 358px at 920px, and 782px at 1440px).
func ComputeWorkbenchColumnWidths(winW float32, mode WorkbenchLayoutMode) (chatW, catalogW float32) {
	switch mode {
	case LayoutModeExpandedThreePane:
		if winW >= 1120 {
			return ChatPaneWidth, CatalogWidth
		}
		if winW >= 900 {
			return 340, 220
		}
		return 300, 196
	case LayoutModeFocusCollapsed:
		if winW >= 840 {
			return ChatPaneWidth, 0
		}
		return 340, 0
	default:
		return winW, 0
	}
}

// uiWorkbenchWindowControls renders the native frameless OS window controls
// ("—" minimize, optional "□" maximize/restore, "×" close-to-tray).
// Per README.md §2.3, this is mounted ONLY at the extreme top-right of the
// entire frame (active App topbar in expanded/focus modes; chat topbar ONLY in
// compact 460x780 single-column mode).
func uiWorkbenchWindowControls(c *ui.Context, keyPrefix string, controls *WindowControls, colors palette, showMaximize bool) {
	ui.Row(c.Key(keyPrefix+"-os-win-controls")).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
		if uiIconButton(c, keyPrefix+"-win-minimize", "最小化", iconMinus, iconBtnWindow, colors, false).Clicked() && controls != nil && controls.Minimize != nil {
			controls.Minimize()
		}
		if showMaximize {
			if uiIconButton(c, keyPrefix+"-win-maximize", "最大化或还原", iconSquare, iconBtnWindow, colors, false).Clicked() && controls != nil && controls.ToggleMaximize != nil {
				controls.ToggleMaximize()
			}
		}
		if uiIconButtonStyled(c, keyPrefix+"-win-close", "收起到托盘", iconX, iconBtnWindow, colors, false, ui.Color{}, true).Clicked() && controls != nil && controls.Close != nil {
			controls.Close()
		}
	})
}

// renderWorkbenchShell orchestrates the 4 workbench layout modes on a shared
// continuous 48px topbar baseline (Issue #90 Stage B).
func (s *State) renderWorkbenchShell(
	c *ui.Context,
	colors palette,
	sb SidebarSnapshot,
	proj ViewSnapshotProjection,
	dark bool,
	winW float32,
	mode WorkbenchLayoutMode,
	renderChatColumn func(showWindowControls bool, inWorkbench bool),
	deferAction func(func()),
) {
	switch mode {
	case LayoutModeExpandedThreePane:
		chatW, catW := ComputeWorkbenchColumnWidths(winW, mode)
		sidePaneW := winW - chatW - catW - 1
		if sidePaneW < 260 {
			sidePaneW = 260
		}
		ui.Row(c.Key("workbench-three-pane")).Fill().Background(colors.Canvas).Children(func() {
			ui.Column(c.Key("chat-column")).
				Width(chatW).
				FillHeight().
				Background(colors.Canvas).
				Shrink(0).
				Clip().
				Children(func() {
					renderChatColumn(false, true)
				})
			ui.Box(c).Width(1).FillHeight().Background(colors.Line).Shrink(0)
			s.renderWorkbenchCatalogShelf(c, colors, sb, proj, dark, catW, deferAction)
			ui.Column(c.Key("side-column")).
				Grow(1).
				MinWidth(260).
				FillHeight().
				Background(colors.Canvas).
				Clip().
				Children(func() {
					s.renderWorkbenchActiveAppPane(c, colors, sb, proj, dark, sidePaneW, mode, deferAction)
				})
		})

	case LayoutModeFocusCollapsed:
		chatW, _ := ComputeWorkbenchColumnWidths(winW, mode)
		sidePaneW := winW - chatW - 1
		if sidePaneW < 300 {
			sidePaneW = 300
		}
		ui.Row(c.Key("workbench-focus-two-pane")).Fill().Background(colors.Canvas).Children(func() {
			ui.Column(c.Key("chat-column")).
				Width(chatW).
				FillHeight().
				Background(colors.Canvas).
				Shrink(0).
				Clip().
				Children(func() {
					renderChatColumn(false, true)
				})
			ui.Box(c).Width(1).FillHeight().Background(colors.Line).Shrink(0)
			ui.Column(c.Key("side-column")).
				Grow(1).
				MinWidth(300).
				FillHeight().
				Background(colors.Canvas).
				Clip().
				Children(func() {
					s.renderWorkbenchActiveAppPane(c, colors, sb, proj, dark, sidePaneW, mode, deferAction)
				})
		})

	case LayoutModeNarrowOverlay:
		s.renderWorkbenchActiveAppPane(c, colors, sb, proj, dark, winW, mode, deferAction)

	default:
		ui.Column(c.Key("compact-single-column")).Fill().Background(colors.Canvas).Children(func() {
			renderChatColumn(true, false)
		})
	}

	if sb.PendingCloseConfirm != nil {
		s.renderCloseDraftConfirmModal(c, colors, sb.PendingCloseConfirm, deferAction)
	}
	if s.sidebar != nil && s.sidebar.isConnectPopoverOpen() {
		s.renderConnectAppPopover(c, colors, proj, dark, deferAction)
	}
}

// renderWorkbenchChatHeader renders the 48px main-conversation topbar.
// In expanded/focus modes (inWorkbench == true), OS window controls are
// strictly omitted from the chat topbar and live exclusively at the extreme
// top-right of the entire workbench frame.
func (s *State) renderWorkbenchChatHeader(
	c *ui.Context,
	colors palette,
	sb SidebarSnapshot,
	proj ViewSnapshotProjection,
	dark bool,
	showWindowControls bool,
	inWorkbench bool,
	deferAction func(func()),
) {
	busy := s.status.Busy || s.streamingActive || s.status.AgentStarting
	remCount := s.activeReminderCountLocked()
	modelUnavailable := s.isModelUnavailableLocked()

	statusDot := colors.Success
	statusTooltip := "生命循环运行中"
	switch {
	case s.coreOffline:
		statusDot = colors.Danger
		statusTooltip = "Core 离线"
	case modelUnavailable:
		statusDot = colors.Warning
		statusTooltip = "Core 运行中 · 暂无可用模型"
		if !s.activeAgentInstalledLocked() {
			statusTooltip = "Core 运行中 · 暂无可用模型（需要选择 Agent）"
		}
	case busy:
		statusDot = colors.Accent
		if t := strings.TrimSpace(s.ActiveToolTitle); t != "" {
			statusTooltip = t
		} else {
			statusTooltip = "桃乐丝思考中…"
		}
	case !s.status.AgentConnected:
		statusDot = colors.Text3
		statusTooltip = "待连接 · " + s.activeAgentDisplayNameLocked()
	}

	defaultWorkbenchAppID := SystemAppSettingsID
	switch {
	case remCount > 0:
		defaultWorkbenchAppID = SystemAppScheduleID
	case len(s.tasks) > 0:
		defaultWorkbenchAppID = SystemAppBoardID
	}

	ui.Row(c.Key("chat-topbar")).
		FillWidth().
		Height(TopBarHeight).
		Background(colors.Surface).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Line).
		DragWindow().
		Padding(0, WorkbenchSpaceMD, 0, WorkbenchSpaceLG).
		Gap(WorkbenchSpaceSM).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			// Left: avatar + "桃乐丝" + inline Life Loop status dot
			ui.Row(c).Grow(1).MinWidth(0).Gap(WorkbenchSpaceSM).AlignItems(ui.Center).Children(func() {
				uiDotAvatar(c, 30)
				ui.Row(c).Gap(6).AlignItems(ui.Center).MinWidth(0).Children(func() {
					ui.Text(c, "桃乐丝").
						Font(fontDisplay).
						FontSize(14.5).
						FontWeight(600).
						LineHeight(1.25).
						TextColor(colors.Text).
						NoWrap()
					ui.Box(c).Tooltip(statusTooltip).Role(ui.RoleStatus).Label(statusTooltip).Children(func() {
						uiDot(c, statusDot, 8)
					})
				})
			})

			// Single unified workbench toggle button with overlaid reminder badge.
			ui.Box(c).Size(30, 30).Center().Shrink(0).Children(func() {
				if !inWorkbench {
					appsActive := sb.DrawerOpen || sb.ActivePanel != nil
					tooltip := "展开工作台与侧边应用"
					if remCount > 0 {
						tooltip = fmt.Sprintf("展开工作台与侧边应用（%d 条待处理提醒）", remCount)
					}
					if uiIconButton(c, "hdr-apps", "工作台", iconPanelRight, iconBtnWindow, colors, appsActive).Tooltip(tooltip).Clicked() && s.sidebar != nil {
						if !sb.BackendAvailable {
							s.sidebar.SetDrawerOpen(!sb.DrawerOpen)
						} else if sb.ActivePanel != nil && !sb.NarrowShowingSide {
							s.sidebar.ShowSidePane()
						} else {
							controls := s.windowControls
							sidebar := s.sidebar
							targetApp := defaultWorkbenchAppID
							deferAction(func() {
								if controls != nil && controls.Size != nil && controls.Resize != nil {
									curW, curH := controls.Size()
									if newW, newH, ok := sidebar.PlanWindowExpand(curW, curH); ok {
										controls.Resize(newW, newH)
									}
								}
								sidebar.SetCatalogCollapsed(false)
								if _, openErr := s.OpenSystemApp(targetApp); openErr != nil {
									s.mu.Lock()
									s.errorBanner = fmt.Sprintf("打开系统 App (%s) 失败：%v", targetApp, openErr)
									s.mu.Unlock()
								}
							})
						}
					}
				} else {
					tooltip := "收起工作台"
					if remCount > 0 {
						tooltip = fmt.Sprintf("收起工作台（%d 条待处理提醒）", remCount)
					}
					if uiIconButton(c, "hdr-collapse-workbench", "收起工作台", iconPanelRight, iconBtnWindow, colors, true).Tooltip(tooltip).Clicked() && s.sidebar != nil {
						controls := s.windowControls
						deferAction(func() {
							if collapsed, _ := s.sidebar.CollapseWorkbench(); collapsed && controls != nil && controls.Resize != nil {
								if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
									controls.Resize(w, h)
								}
							}
						})
					}
				}
				if remCount > 0 {
					badgeText := fmt.Sprintf("%d", remCount)
					if remCount > 99 {
						badgeText = "99+"
					}
					ui.Box(c).
						Absolute().
						Top(0).
						Right(0).
						MinWidth(15).
						Height(15).
						Padding(0, 4).
						Radius(7.5).
						Background(colors.Accent).
						Center().
						PassThrough().
						Children(func() {
							ui.Text(c, badgeText).
								FontSize(10).
								FontWeight(600).
								LineHeight(1).
								TextColor(colors.OnAccent).
								FontFeatures("tnum").
								NoWrap()
						})
				}
			})

			if showWindowControls {
				uiVSep(c, colors)
				uiWorkbenchWindowControls(c, "chat", s.windowControls, colors, false)
			}
		})
}

// renderWorkbenchActiveAppPane renders the right-hand active App zone (or
// full-width narrow overlay) with:
//   - Continuous 48px topbar baseline
//   - Collapsed focus mode reopen pill ("应用目录 (N) ▸ ⌘K" + "M 已打开")
//   - Active App title + 3-tier trust badge + unsaved draft pill
//   - App toolbar ("刷新" / "固定" / "关闭当前视图" with distinct tab_close icon)
//   - 1px vertical hairline separator
//   - Native OS window controls at the extreme top-right of the frame
func (s *State) renderWorkbenchActiveAppPane(
	c *ui.Context,
	colors palette,
	sb SidebarSnapshot,
	proj ViewSnapshotProjection,
	dark bool,
	sidePaneW float32,
	mode WorkbenchLayoutMode,
	deferAction func(func()),
) {
	if sb.ActivePanel == nil {
		return
	}
	panel := *sb.ActivePanel
	narrow := mode == LayoutModeNarrowOverlay
	focusCollapsed := mode == LayoutModeFocusCollapsed
	isDeepView := IsDeepViewSideAppID(panel.AppID)
	domain := ResolveWorkbenchTrustDomain(panel.Trust, panel.Origin, panel.IsMCPApp)
	trustDetail := ""
	if domain == TrustDomainMCP {
		trustDetail = panel.ServerLabel
	}

	showRefresh := !isDeepView || panel.DataTrust == model.ViewTrustHostVerified
	// Compute responsive topbar budgets so the title and trust badge never crush
	// or overflow onto the right-hand toolbar / OS window controls at 760-1440px.
	compactReopenPill := focusCollapsed && sidePaneW < 660
	rightFixed := float32(24 + 9 + 24) // horizontal padding + vsep + gaps
	if showRefresh {
		rightFixed += 88
	} else {
		rightFixed += 58
	}
	if narrow {
		rightFixed += 58
	} else {
		rightFixed += 88
	}
	leftFixed := float32(0)
	if narrow {
		leftFixed += 132 // "返回对话" + "切换应用" + gap
	}
	if focusCollapsed {
		if compactReopenPill {
			leftFixed += 116
		} else {
			leftFixed += 240
		}
	}
	middleBudget := sidePaneW - rightFixed - leftFixed
	badgeMode := trustBadgeFull
	switch {
	case middleBudget < 120:
		badgeMode = trustBadgeDot
	case middleBudget < 240:
		badgeMode = trustBadgeShort
	}

	container := ui.Column(c.Key("side-app-container")).
		Fill().
		Background(colors.Canvas)
	if narrow && !sb.DrawerOpen && container.OverlayShortcut(0, ui.KeyEscape) {
		s.restoreChatScrollPending = true
		s.restoreComposerFocus = true
		if s.sidebar != nil {
			s.sidebar.BackToChat()
		}
	}

	container.Children(func() {
		// Continuous 48px Active App Topbar
		ui.Row(c.Key("side-app-header")).
			FillWidth().
			Height(TopBarHeight).
			Background(colors.Surface).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Line).
			DragWindow().
			Padding(0, WorkbenchSpaceMD, 0, WorkbenchSpaceMD).
			Gap(WorkbenchSpaceSM).
			AlignItems(ui.Center).
			Shrink(0).
			Children(func() {
				if narrow {
					if uiButton(c, "side-back-chat", "返回对话", iconArrowLeft, btnGhost, colors, false).Clicked() {
						s.restoreChatScrollPending = true
						s.restoreComposerFocus = true
						if s.sidebar != nil {
							s.sidebar.BackToChat()
						}
					}
					if uiIconButton(c, "narrow-app-switcher", "切换应用", iconFolder, iconBtnWindow, colors, sb.DrawerOpen).
						Tooltip("打开应用目录切换其他视图").
						Clicked() && s.sidebar != nil {
						s.sidebar.SetDrawerOpen(!sb.DrawerOpen)
					}
				}

				// Collapsed focus mode reopen pill: full "应用目录 (N) ▸ ⌘K" + "M 已打开" on wide panes,
				// compact "目录 (N)" pill when sidePaneW < 660px so title & badges stay clear.
				if focusCollapsed {
					totalApps := sb.CatalogCount
					if totalApps < len(sb.OpenTabs) {
						totalApps = len(sb.OpenTabs)
					}
					shortcutLbl := catalogSearchShortcutLabel()
					reopenTooltip := fmt.Sprintf("展开分类应用目录 (%s) · %d 已打开", shortcutLbl, len(sb.OpenTabs))
					reopenPill := ui.ButtonBase(c.Key("focus-reopen-catalog")).
						Height(28).
						PaddingX(8).
						Gap(5).
						AlignItems(ui.Center).
						Radius(WorkbenchRadiusFull).
						Background(colors.Surface2).
						Border(1, colors.Line).
						Label("展开应用目录").
						Tooltip(reopenTooltip).
						Cursor(ui.CursorPointer).
						Transition(uiColorTransition).
						Shrink(0)
					if reopenPill.Hovered() {
						reopenPill.Background(colors.AccentSoft)
					}
					reopenPill.Children(func() {
						ui.Icon(c, iconFolder).FontSize(13).TextColor(colors.Accent).Shrink(0)
						pillLabel := fmt.Sprintf("应用目录 (%d)", totalApps)
						if compactReopenPill {
							pillLabel = fmt.Sprintf("目录 (%d)", totalApps)
						}
						ui.Text(c, pillLabel).
							FontSize(11.5).FontWeight(500).TextColor(colors.Text).FontFeatures("tnum").NoWrap()
						if !compactReopenPill {
							ui.Icon(c, iconChevronRight).FontSize(12).TextColor(colors.Text3).Shrink(0)
							ui.Box(c).Padding(1, 4).Radius(4).Background(colors.Surface).Border(1, colors.Line).Shrink(0).Children(func() {
								ui.Text(c, shortcutLbl).FontSize(10).TextColor(colors.Text3).NoWrap()
							})
						}
					})
					if reopenPill.Clicked() && s.sidebar != nil {
						s.sidebar.SetCatalogCollapsed(false)
					}

					if !compactReopenPill {
						ui.Text(c, fmt.Sprintf("%d 已打开", len(sb.OpenTabs))).
							FontSize(11).TextColor(colors.Text2).FontFeatures("tnum").NoWrap().Shrink(0)
					}
					uiVSep(c, colors)
				}

				// App title + adaptive 3-tier trust badge + optional draft indicator (clipped to prevent overflow)
				ui.Row(c).Grow(1).MinWidth(0).Gap(WorkbenchSpaceSM).AlignItems(ui.Center).Clip().Children(func() {
					ui.Text(c, panel.Title).
						Font(fontDisplay).
						FontSize(14).
						FontWeight(600).
						TextColor(colors.Text).
						MaxLines(1).
						Ellipsis("…").
						Shrink(1).
						MinWidth(0)
					if isDeepView {
						uiDeepViewBadgeAdaptive(c, panel.DataTrust, badgeMode, colors)
					} else {
						uiTrustDomainBadgeAdaptive(c, domain, trustDetail, badgeMode, colors)
					}
					if strings.TrimSpace(panel.LocalDraft) != "" {
						draftLabel := "草稿未存"
						if middleBudget < 150 {
							draftLabel = "草稿"
						}
						ui.Box(c).Padding(2, 6).Radius(WorkbenchRadiusSM).Background(colors.Surface2).Shrink(0).Children(func() {
							ui.Text(c, draftLabel).FontSize(10.5).FontWeight(500).TextColor(colors.Text2).NoWrap()
						})
					}
				})

				// App-level toolbar: Refresh / Pin / Close Current View (tab_close)
				ui.Row(c.Key("side-app-toolbar")).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
					if showRefresh && uiIconButton(c, "side-refresh", "刷新", iconRefresh, iconBtnWindow, colors, false).Tooltip("刷新当前视图").Clicked() {
						if s.sidebar != nil {
							appID := panel.AppID
							deferAction(func() {
								_, _ = s.RefreshSideApp(appID)
							})
						}
					}

					pinLabel := "固定"
					if panel.Pinned {
						pinLabel = "已固定"
					}
					pinTint := ui.Color{}
					if panel.Pinned {
						pinTint = colors.Accent
					}
					if uiIconButtonStyled(c, "side-pin", pinLabel, iconPin, iconBtnWindow, colors, panel.Pinned, pinTint, false).Tooltip("固定到常用").Clicked() {
						if s.sidebar != nil {
							s.sidebar.TogglePin(panel.AppID)
						}
					}

					if uiIconButton(c, "side-close", "关闭当前视图", iconTabClose, iconBtnWindow, colors, false).
						Tooltip("关闭当前视图（含未保存草稿时先确认）").
						Clicked() {
						if s.sidebar != nil {
							appID := panel.AppID
							controls := s.windowControls
							deferAction(func() {
								if closed, _ := s.sidebar.RequestCloseApp(appID); closed {
									if narrow && len(s.sidebar.Snapshot().OpenTabs) == 0 {
										s.mu.Lock()
										s.restoreChatScrollPending = true
										s.restoreComposerFocus = true
										s.mu.Unlock()
									}
									if controls != nil && controls.Resize != nil {
										if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
											controls.Resize(w, h)
										}
									}
								}
							})
						}
					}
				})

				// 1px vertical hairline separating App toolbar from OS window controls
				uiVSep(c, colors)

				// Native frameless OS window controls fixed at extreme top-right
				uiWorkbenchWindowControls(c, "workbench", s.windowControls, colors, !narrow)
			})

		// External Sandbox Safety Strip (warm amber, Screen 03)
		if domain == TrustDomainExternalSandbox && panel.Status != ViewStatusDegraded {
			tok := trustDomainTokensForPalette(TrustDomainExternalSandbox, colors)
			ui.Row(c.Key("sandbox-safety-strip")).
				FillWidth().
				Padding(6, WorkbenchSpaceLG).
				Gap(WorkbenchSpaceSM).
				Background(tok.BannerBg).
				BorderWidth(0, 0, 1, 0).
				BorderColor(tok.BannerBorder).
				AlignItems(ui.Center).
				Shrink(0).
				Children(func() {
					ui.Icon(c, iconTriangleAlert).FontSize(14).TextColor(tok.Foreground).Shrink(0)
					ui.Text(c, "外部沙箱页面 · 桃乐丝仅按需读取已锁定选区，写入前核对文档版本，绝不静默覆盖你的本地草稿。").
						FontSize(11.5).TextColor(tok.Foreground).MaxLines(2).Grow(1).MinWidth(0)
				})
		}

		// Surface WebView load failures visibly instead of a silent blank pane.
		if panel.Status != ViewStatusDegraded && strings.TrimSpace(panel.LastError) != "" {
			ui.Row(c.Key("side-load-error-strip")).
				FillWidth().
				Padding(6, WorkbenchSpaceLG).
				Gap(WorkbenchSpaceSM).
				Background(colors.DangerSoft).
				BorderWidth(0, 0, 1, 0).
				BorderColor(colors.Danger.Alpha(0.32)).
				AlignItems(ui.Center).
				Shrink(0).
				Children(func() {
					ui.Icon(c, iconTriangleAlert).FontSize(14).TextColor(colors.Danger).Shrink(0)
					ui.Text(c, "页面加载失败："+panel.LastError).
						FontSize(11.5).TextColor(colors.Danger).MaxLines(2).Grow(1).MinWidth(0)
				})
		}

		// Body: native WebView surface, degraded fallback, or offline preview
		ui.Column(c.Key("side-app-body")).
			FillWidth().
			Grow(1).
			MinHeight(0).
			Children(func() {
				switch {
				case panel.Status == ViewStatusDegraded:
					s.renderSideDegradedFallback(c, colors, panel, proj)
				case panel.NativeView != nil:
					ui.WebView(c, panel.NativeView).FillWidth().Grow(1)
				default:
					s.renderSideSimulatedPreview(c, colors, panel, proj)
				}
			})
	})
}

func (m *SidebarManager) isConnectPopoverOpen() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connectPopoverOpen
}

func (s *State) renderConnectAppPopover(c *ui.Context, colors palette, proj ViewSnapshotProjection, dark bool, deferAction func(func())) {
	if s.sidebar == nil {
		return
	}
	scrim := ui.Box(c.Key("connect-app-scrim")).
		Absolute().
		Top(0).Right(0).Bottom(0).Left(0).
		Background(colors.Scrim).
		Center()
	if scrim.OverlayShortcut(0, ui.KeyEscape) {
		s.sidebar.mu.Lock()
		s.sidebar.connectPopoverOpen = false
		s.sidebar.mu.Unlock()
		return
	}
	scrim.Children(func() {
		ui.Column(c.Key("connect-app-dialog")).
			Width(380).
			Padding(18).
			Gap(10).
			Radius(WorkbenchRadiusMD).
			Background(colors.Surface).
			Border(1, colors.LineStrong).
			Shadow(0, 12, 32, 0, colors.ShadowPop).
			Children(func() {
				ui.Text(c, "接入外部网页或 MCP App").FontSize(14).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, "外部网页默认运行在只读观察沙箱（暖琥珀信任域），不继承系统权限；MCP App 通过标准 MCP Server 接入。").
					FontSize(12).LineHeight(1.5).TextColor(colors.Text2)
				uiField(c, "connect-url-input", &s.connectURLDraft, "https://docs.example.com", "外部网页地址", true, colors)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
					if uiButton(c, "connect-cancel", "取消", nil, btnGhost, colors, false).Clicked() {
						s.sidebar.mu.Lock()
						s.sidebar.connectPopoverOpen = false
						s.sidebar.mu.Unlock()
					}
					if uiButton(c, "connect-open-web", "以沙箱打开", iconGlobe, btnPrimary, colors, strings.TrimSpace(s.connectURLDraft) == "").Clicked() {
						rawURL := strings.TrimSpace(s.connectURLDraft)
						s.connectURLDraft = ""
						s.sidebar.mu.Lock()
						s.sidebar.connectPopoverOpen = false
						s.sidebar.mu.Unlock()
						deferAction(func() {
							desc := SideAppDescriptor{
								AppID:      externalWebAppID(rawURL),
								Title:      rawURL,
								Trust:      AppTrustExternal,
								Origin:     rawURL,
								InitialURL: rawURL,
								ReadOnly:   true,
							}
							if _, err := s.sidebar.OpenExternalApp(desc, proj, dark); err != nil {
								s.mu.Lock()
								s.errorBanner = fmt.Sprintf("打开外部网页失败：%v", err)
								s.mu.Unlock()
							}
						})
					}
				})
			})
	})
}

// externalWebAppID builds a deterministic, collision-resistant AppID for an
// arbitrary external URL by appending an 8-hex-char SHA-256 suffix of the
// normalized URL to the readable slug prefix.
func externalWebAppID(rawURL string) string {
	canonical := strings.TrimSpace(rawURL)
	sum := sha256.Sum256([]byte(canonical))
	suffix := hex.EncodeToString(sum[:4])
	return "web-" + sanitizeSlug(canonical) + "-" + suffix
}

func sanitizeSlug(raw string) string {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	cleaned = slugSanitizeRe.ReplaceAllString(cleaned, "-")
	cleaned = strings.Trim(cleaned, "-")
	if cleaned == "" {
		return "external"
	}
	if len(cleaned) > 32 {
		cleaned = cleaned[:32]
	}
	return cleaned
}
