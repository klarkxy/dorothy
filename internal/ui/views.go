package ui

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"dorothy/internal/model"
)

type chatRowKind int

const (
	chatRowDate chatRowKind = iota
	chatRowMessage
	chatRowStreaming
	chatRowWelcomeBack
)

type chatDisplayRow struct {
	kind       chatRowKind
	key        string
	dateLabel  string
	msg        model.HistoryMessage
	segOrdinal int
	awayGap    time.Duration
	lastMsgTS  time.Time
}

// Render builds Dorothy's immediate-mode vertical companion interface for one frame.
func (s *State) Render(c *ui.Context) {
	s.mu.Lock()

	if c != nil && c.Theme() != nil {
		s.lastSystemDark = c.Theme().Dark
	}
	dark := resolveDarkMode(s.config.Theme, c)
	colors := paletteFor(dark)
	fontSize := float32(model.ClampFontSize(s.config.FontSize))
	fontStack := resolveChatFontStack(s.config.FontFamily)
	s.md.Theme = buildMarkdownTheme(colors, fontSize, fontStack)

	var pending []model.Command
	enqueue := func(cmd model.Command) {
		pending = append(pending, cmd)
	}
	var postUnlock []func()
	deferAction := func(fn func()) {
		if fn != nil {
			postUnlock = append(postUnlock, fn)
		}
	}

	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	sbSnap := s.sidebar.Snapshot()
	proj := s.sanitizedViewProjectionLocked()

	winW, _ := c.Size()
	wideMode := winW >= wideSplitBreakpoint

	if s.config.EnableDeepUI {
		if s.deepView == nil {
			s.deepView = newDeepViewStore()
		}
		s.deepView.workspaceDir = s.config.WorkspaceDir
		s.deepView.nowFn = s.now
		s.deepView.activeSidePanel = sbSnap.ActivePanel
		s.deepView.wideLayoutMode = wideMode
		s.deepView.onLocateSidePanel = func(appID string) {
			sb := s.sidebar
			deferAction(func() {
				if sb != nil {
					if !sb.ShowSidePane() && appID != "" {
						_, _ = sb.SwitchApp(appID, proj, dark)
					}
				}
			})
		}
		s.deepView.onOpenSideDetail = func(cardKey, title, summary string) {
			sb := s.sidebar
			controls := s.windowControls
			deferAction(func() {
				if controls != nil && controls.Size != nil && controls.Resize != nil {
					curW, curH := controls.Size()
					if newW, newH, ok := sb.PlanWindowExpand(curW, curH); ok {
						controls.Resize(newW, newH)
					}
				}
				if _, err := s.ExpandDeepViewCard(cardKey); err != nil {
					_, _ = sb.OpenReadOnlyDetail(cardKey, title, summary, proj, dark)
				}
			})
		}
		s.md.Code = nil
		s.md.CodeBlock = func(mc *ui.Context, b *markdown.CodeBlockView) {
			info := strings.TrimSpace(b.Info)
			if info == "" {
				info = strings.TrimSpace(b.Language)
			}
			schemaVer, isDeepUI := parseDeepUIFenceInfo(info)
			if !isDeepUI {
				markdown.DefaultCodeBlock(mc, b)
				return
			}
			blockIdx := s.deepViewBlockOrdinal
			s.deepViewBlockOrdinal++
			blockID := fmt.Sprintf("dv-%d", blockIdx)
			var scope DeepViewCardScope
			if s.deepViewStreaming {
				turnID := s.ensureActiveStreamTurnLocked()
				ws := s.activeStreamWorkspace
				if ws == "" {
					ws = s.deepViewWorkspaceIDLocked()
				}
				seg := s.activeStreamSegment
				if seg == "" {
					seg = s.deepViewSegmentIDLocked("")
				}
				scope = DeepViewCardScope{
					WorkspaceID:   ws,
					SegmentID:     seg,
					TurnID:        turnID,
					BlockIndex:    blockIdx,
					BlockID:       blockID,
					SchemaVersion: schemaVer,
					Streaming:     !s.activeStreamAborted,
					FenceOpen:     b.Open,
					Aborted:       s.activeStreamAborted,
				}
			} else {
				scope = DeepViewCardScope{
					WorkspaceID:   s.deepViewWorkspaceIDLocked(),
					SegmentID:     s.deepViewSegmentIDLocked(s.deepViewMsgSegmentID),
					MessageID:     s.deepViewMsgKey,
					BlockIndex:    blockIdx,
					BlockID:       blockID,
					SchemaVersion: schemaVer,
					Streaming:     false,
					FenceOpen:     b.Open,
				}
			}
			cardKey := scope.CanonicalCardKey()
			if cardKey == "" {
				cardKey = fmt.Sprintf("%s#%s", s.deepViewMsgKey, blockID)
			}
			renderDeepUICardWithContext(mc, s.deepView, cardKey, b.Code(), scope, colors, func(prop DeepViewDraftProposal) {
				s.applyDeepViewDraftProposalLocked(prop)
			})
		}
	} else {
		s.md.Code = nil
		s.md.CodeBlock = nil
	}

	if s.sidebar != nil {
		sb := s.sidebar
		deferAction(func() {
			sb.SetWideLayoutMode(wideMode)
		})
	}
	hasSidePanel := sbSnap.ActivePanel != nil
	layoutMode := ResolveWorkbenchLayoutMode(winW, hasSidePanel, sbSnap.NarrowShowingSide, sbSnap.CatalogCollapsed)

	root := ui.Themed(c, buildDorothyTheme(dark, fontSize, fontStack)).Fill().Background(colors.Canvas)
	if (root.Shortcut(ui.Cmd, ui.KeyK) || root.Shortcut(ui.Ctrl, ui.KeyK)) && s.sidebar != nil {
		s.sidebar.TriggerCatalogSearchFocus()
	}
	root.Children(func() {
		page := s.activeOverlay
		if page == OverlayAgentPicker {
			page = s.pickerOrigin
		}
		switch page {
		case OverlayMemory:
			s.renderMemoryPage(c, colors, enqueue)
		case OverlayReminders:
			s.renderRemindersPage(c, colors, enqueue)
		case OverlaySettings:
			s.renderSettingsPage(c, colors, enqueue)
		default:
			renderChatColumn := func(showWindowControls bool, inWorkbench bool) {
				s.renderWorkbenchChatHeader(c, colors, sbSnap, proj, dark, showWindowControls, inWorkbench, deferAction)
				s.renderOfflineResilienceBanner(c, colors, sbSnap, deferAction)
				s.renderInlineBanners(c, colors, enqueue)
				s.renderChatStreamWithSync(c, colors, &s.md, sbSnap, wideMode, enqueue, deferAction)
				s.renderComposer(c, colors, sbSnap, enqueue, deferAction)
			}
			s.renderWorkbenchShell(c, colors, sbSnap, proj, dark, winW, layoutMode, renderChatColumn, deferAction)
		}
		if sbSnap.DrawerOpen {
			s.renderAppsDrawerPopover(c, colors, sbSnap, deferAction)
		}
		if s.activeOverlay == OverlayAgentPicker {
			s.renderAgentPickerPopover(c, colors, enqueue)
		}
	})

	if s.mcpApps != nil {
		mcpHost := s.mcpApps
		appearance := s.currentAppearanceLocked(s.lastSystemDark)
		deferAction(func() {
			mcpHost.SyncAppearance(appearance)
		})
	}
	if s.deepViewSide != nil {
		dvHost := s.deepViewSide
		curFontSize := int(fontSize)
		deferAction(func() {
			dvHost.SyncIfDirty(dark, curFontSize)
		})
	}

	s.mu.Unlock()
	s.sendCommands(pending)
	for _, fn := range postUnlock {
		fn()
	}
}

func (s *State) renderHeaderBar(c *ui.Context, colors palette, sb SidebarSnapshot, proj ViewSnapshotProjection, dark bool, deferAction func(func())) {
	busy := s.status.Busy || s.streamingActive || s.status.AgentStarting
	remCount := s.activeReminderCountLocked()

	presenceText := "已连接 · " + s.activeAgentDisplayNameLocked()
	presenceDot := colors.Success
	if !s.status.AgentConnected && !s.activeAgentInstalledLocked() {
		presenceText = "需要选择 Agent"
		presenceDot = colors.Danger
	} else if !s.status.AgentConnected {
		presenceText = "待连接 · " + s.activeAgentDisplayNameLocked()
		presenceDot = colors.Text3
	}
	if busy {
		presenceDot = colors.Accent
		switch {
		case strings.TrimSpace(s.ActiveToolTitle) != "":
			presenceText = strings.TrimSpace(s.ActiveToolTitle)
		case s.status.AgentStarting:
			presenceText = "正在连接…"
		default:
			presenceText = "桃乐丝思考中…"
		}
	}

	ui.Row(c).
		FillWidth().
		Height(52).
		Background(colors.Canvas).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Line).
		DragWindow().
		Padding(0, 8, 0, 16).
		Gap(4).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			// Left: pink whale avatar + serif "桃乐丝" + presence line
			ui.Row(c).Grow(1).MinWidth(0).Gap(10).AlignItems(ui.Center).Children(func() {
				uiDotAvatar(c, 32)
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, "桃乐丝").
						Font(fontDisplay).
						FontSize(15).
						FontWeight(600).
						LineHeight(1.25).
						TextColor(colors.Text).
						NoWrap()
					ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
						uiDot(c, presenceDot, 6)
						ui.Text(c, presenceText).MinWidth(0).Grow(1).
							FontSize(11.5).
							LineHeight(1.3).
							TextColor(colors.Text2).
							MaxLines(1).
							Ellipsis("…")
					})
				})
			})

			// Right: icon buttons (侧边 App / 记忆 / 提醒 with count badge / 设置) + vsep + window controls
			appsActive := sb.DrawerOpen || sb.ActivePanel != nil
			if uiIconButton(c, "hdr-apps", "侧边 App", iconGlobe, iconBtnBar, colors, appsActive).Clicked() && s.sidebar != nil {
				s.sidebar.SetDrawerOpen(!sb.DrawerOpen)
			}

			// Redirect legacy Settings, Memory, and Schedule entries into their
			// built-in local System WebView Apps when WebView is available (Issue #17, D105, V2-44).
			// When WebView is unavailable, preserve the minimal native fallback recovery path.
			openOrFallback := func(systemAppID string, fallbackOverlay OverlayKind) {
				if sb.BackendAvailable && s.sidebar != nil {
					controls := s.windowControls
					sysApps := s.systemApps
					sidebar := s.sidebar
					deferAction(func() {
						if controls != nil && controls.Size != nil && controls.Resize != nil {
							curW, curH := controls.Size()
							if newW, newH, ok := sidebar.PlanWindowExpand(curW, curH); ok {
								controls.Resize(newW, newH)
							}
						}
						var openErr error
						if sysApps != nil {
							_, openErr = sysApps.OpenSystemApp(systemAppID, proj, dark)
						} else {
							_, openErr = sidebar.OpenApp(systemAppID, proj, dark)
						}
						if openErr != nil {
							s.mu.Lock()
							s.errorBanner = fmt.Sprintf("打开系统 App (%s) 失败：%v", systemAppID, openErr)
							s.mu.Unlock()
						}
					})
					return
				}
				s.activeOverlay = fallbackOverlay
				if fallbackOverlay == OverlaySettings {
					s.settingsSaved = ""
				}
			}

			memActive := sb.ActiveAppID == SystemAppMemoryID
			if uiIconButton(c, "hdr-memory", "记忆", iconBookOpen, iconBtnBar, colors, memActive).Clicked() {
				openOrFallback(SystemAppMemoryID, OverlayMemory)
			}

			schedActive := sb.ActiveAppID == SystemAppScheduleID
			ui.Box(c).Size(32, 32).Shrink(0).Children(func() {
				if uiIconButton(c, "hdr-reminders", "提醒", iconBell, iconBtnBar, colors, schedActive).Clicked() {
					openOrFallback(SystemAppScheduleID, OverlayReminders)
				}
				if remCount > 0 {
					badgeText := fmt.Sprintf("%d", remCount)
					if remCount > 99 {
						badgeText = "99+"
					}
					ui.Box(c).
						Absolute().
						Top(1).
						Right(0).
						MinWidth(15).
						Height(15).
						Padding(0, 4).
						Radius(7.5).
						Background(colors.Accent).
						Shadow(0, 0, 0, 2, colors.Canvas).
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

			setActive := sb.ActiveAppID == SystemAppSettingsID
			if uiIconButton(c, "hdr-settings", "设置", iconSettings, iconBtnBar, colors, setActive).Clicked() {
				openOrFallback(SystemAppSettingsID, OverlaySettings)
			}

			uiVSep(c, colors)
			uiWindowButtons(c, s.windowControls, colors)
		})
}

func (s *State) renderInlineBanners(c *ui.Context, colors palette, enqueue func(model.Command)) {
	if s.reminderBanner != "" {
		whenLabel := "提醒"
		if !s.reminderBannerAt.IsZero() {
			whenLabel = "提醒 · " + s.reminderBannerAt.Local().Format("15:04")
		}
		ui.Box(c).FillWidth().Padding(10, 18, 0, 18).Shrink(0).Children(func() {
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Start).
				Gap(10).
				Padding(10, 12).
				Radius(12).
				Background(colors.AccentSoft).
				Children(func() {
					ui.Box(c).Margin(2, 0, 0, 0).Shrink(0).Children(func() {
						ui.Icon(c, iconBellRing).FontSize(16).TextColor(colors.Accent)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
						ui.Text(c, whenLabel).
							FontSize(11.5).
							FontWeight(500).
							TextColor(colors.Accent).
							FontFeatures("tnum").
							NoWrap()
						ui.Scroll(c.Key("reminder-body")).FillWidth().MaxHeight(72).Children(func() {
							ui.Text(c, s.reminderBanner).FontSize(13.5).LineHeight(1.5).TextColor(colors.Text).Selectable()
						})
						ui.Row(c).Gap(6).Margin(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
							ack := ui.ButtonBase(c.Key("dismiss-reminder")).
								Height(26).
								PaddingX(10).
								Radius(7).
								Center().
								Cursor(ui.CursorPointer).
								Background(colors.Surface).
								Border(1, colors.Line).
								Transition(uiColorTransition)
							if ack.Hovered() {
								ack.Background(colors.Surface2)
							}
							ack.Children(func() {
								ui.Text(c, "知道了").FontSize(12).TextColor(colors.Text).NoWrap()
							})
							if ack.Clicked() {
								s.reminderBanner = ""
							}

							snooze := ui.ButtonBase(c.Key("snooze-reminder")).
								Height(26).
								PaddingX(10).
								Radius(7).
								Center().
								Cursor(ui.CursorPointer).
								Transition(uiColorTransition)
							snoozeFg := colors.Text2
							if snooze.Hovered() {
								snooze.Background(colors.Hover)
								snoozeFg = colors.Text
							}
							snooze.Children(func() {
								ui.Text(c, "10 分钟后再提醒").FontSize(12).TextColor(snoozeFg).NoWrap()
							})
							if snooze.Clicked() {
								fireAt := s.now().Add(10 * time.Minute)
								text := s.reminderBanner
								s.reminderBanner = ""
								enqueue(model.Command{
									Kind:   model.CmdAddReminder,
									Text:   text,
									FireAt: &fireAt,
								})
							}
						})
					})
				})
		})
	}
	if s.errorBanner != "" {
		ui.Box(c).FillWidth().Padding(8, 16, 0, 16).Shrink(0).Children(func() {
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(10).
				Padding(8, 12).
				Radius(10).
				Background(colors.DangerSoft).
				Border(1, colors.Danger.Alpha(0.18)).
				Children(func() {
					ui.Scroll(c.Key("error-body")).Grow(1).MinWidth(0).MaxHeight(56).Children(func() {
						message := s.errorBanner
						if strings.HasPrefix(message, "core_offline:") {
							message = "与本地 Core 的连接已断开，正在重连。草稿保留在当前窗口。"
						}
						ui.Text(c, message).FontSize(12.5).LineHeight(1.45).TextColor(colors.Danger).Selectable()
					})
					if uiButton(c, "dismiss-error", "关闭", nil, btnGhost, colors, false).Clicked() {
						s.errorBanner = ""
					}
				})
		})
	}
}

func (s *State) renderChatStreamWithSync(c *ui.Context, colors palette, mdOpts *markdown.Options, sb SidebarSnapshot, wideMode bool, enqueue func(model.Command), deferAction func(func())) {
	if len(s.summaryCards) > 0 {
		ui.Column(c.Key("chat-stream-wrap")).FillWidth().Grow(1).MinHeight(0).Children(func() {
			s.renderChatStream(c, colors, mdOpts, enqueue)
			ui.Scroll(c.Key("chat-summary-cards")).FillWidth().MaxHeight(180).Padding(0, WorkbenchSpaceLG, WorkbenchSpaceSM, WorkbenchSpaceLG).Gap(WorkbenchSpaceSM).Shrink(0).Children(func() {
				s.renderStreamSummaryCards(c, colors, sb, wideMode, deferAction)
			})
		})
		return
	}
	s.renderChatStream(c, colors, mdOpts, enqueue)
}

func (s *State) renderChatStream(c *ui.Context, colors palette, mdOpts *markdown.Options, enqueue func(model.Command)) {
	rows := s.buildDisplayRowsLocked()
	if len(rows) == 0 {
		s.renderEmptyChatState(c, colors, enqueue)
		return
	}

	winW, _ := c.Size()
	maxBubbleW := winW * 0.84
	if maxBubbleW < 220 {
		maxBubbleW = 220
	}
	if maxBubbleW > 420 {
		maxBubbleW = 420
	}

	firstVis, lastVis := s.chatList.Visible()
	if s.restoreChatScrollPending {
		s.restoreChatScrollPending = false
		if !s.chatFollowEnd && s.chatScrollSavedRow >= 0 && len(rows) > 0 {
			targetRow := s.chatScrollSavedRow
			if targetRow >= len(rows) {
				targetRow = len(rows) - 1
			}
			s.chatList.FollowEnd = false
			s.chatList.ScrollTo(targetRow, ui.Start)
			s.chatList.HoldPlace()
		} else {
			s.chatFollowEnd = true
			s.chatList.FollowEnd = true
		}
	} else {
		if lastVis >= 0 {
			atEnd := s.chatList.AtEnd()
			s.chatFollowEnd = atEnd
			if !atEnd {
				s.chatScrollSavedRow = firstVis
			} else {
				s.chatScrollSavedRow = -1
			}
		}
		s.chatList.FollowEnd = s.chatFollowEnd
	}
	s.chatList.Key = func(i int) any {
		if i >= 0 && i < len(rows) {
			return rows[i].key
		}
		return i
	}

	ui.Column(c).FillWidth().Grow(1).MinHeight(0).Children(func() {
		ui.List(c, &s.chatList, len(rows), func(i int) {
			row := rows[i]
			switch row.kind {
			case chatRowDate:
				s.renderDateDivider(c, row.dateLabel, colors)
			case chatRowMessage:
				s.renderHistoryMessage(c, row.msg, row.segOrdinal, maxBubbleW, colors, mdOpts, enqueue)
			case chatRowStreaming:
				s.renderStreamingReply(c, colors, mdOpts)
			case chatRowWelcomeBack:
				s.renderWelcomeBackCard(c, row.awayGap, row.lastMsgTS, colors, enqueue)
			}
		}).Grow(1).MinHeight(0).FillWidth().Padding(16, 18, 10, 18).Gap(16)
		if _, last := s.chatList.Visible(); last >= 0 && !s.chatList.AtEnd() {
			ui.Box(c).Absolute().Bottom(8).Right(18).Radius(16).Background(colors.Surface).
				Border(1, colors.Line).Shadow(0, 3, 10, 0, colors.ShadowPop).Children(func() {
				if uiButton(c, "jump-latest", "回到最新", iconChevronDown, btnGhost, colors, false).Clicked() {
					s.chatFollowEnd = true
					s.chatScrollSavedRow = -1
					s.chatList.FollowEnd = true
					s.chatList.ScrollToEnd()
				}
			})
		}
	})
}

func (s *State) renderEmptyChatState(c *ui.Context, colors palette, enqueue func(model.Command)) {
	installed := s.installedAgentsLocked()
	activeMissing := !s.activeAgentInstalledLocked()

	ui.Column(c).FillWidth().Grow(1).MinHeight(0).Justify(ui.Center).Children(func() {
		ui.Scroll(c).FillWidth().Shrink(1).MinHeight(0).AlignItems(ui.Center).
			Padding(18, 22, 26, 22).Gap(12).Children(func() {
			uiDotAvatar(c, 68)
			greeting := "我是桃乐丝。"
			if addr := model.NormalizeAddress(s.config.Address); addr != "" && addr != model.DefaultAddress {
				greeting = "你好，" + addr + "，我是桃乐丝。"
			}
			ui.Text(c, greeting).Font(fontDisplay).FontSize(21).FontWeight(600).
				LineHeight(1.35).TextAlign(ui.Center).TextColor(colors.Text)

			if !activeMissing {
				ui.Text(c, "直接把要推进的事交给我吧。").FontSize(14).TextColor(colors.Text2)
				return
			}
			if len(installed) == 0 {
				ui.Text(c, "还没找到本机 Agent。配置后就可以开始对话。").
					FontSize(13).TextAlign(ui.Center).TextColor(colors.Text2)
				if uiButton(c, "empty-add", "添加自定义 Agent", iconPlus, btnPrimary, colors, false).Clicked() {
					s.openPickerLocked(enqueue)
					s.pickerShowAddCustom = true
				}
				return
			}
			ui.Text(c, "当前 Agent 不可用，选一个已安装的开始对话。").
				FontSize(13).TextAlign(ui.Center).TextColor(colors.Text2)
			ui.Row(c).FillWidth().Wrap().Justify(ui.Center).Gap(6).Children(func() {
				for _, agent := range installed {
					if uiQChip(c, "empty-pick-"+agent.ID, compactAgentName(agent.Name), nil, false, colors).Clicked() {
						next := s.config.Harness
						next.Kind = model.HarnessKind(agent.ID)
						next.Model, next.Effort = "", ""
						enqueue(model.Command{Kind: model.CmdSwitchHarness, Harness: &next})
					}
				}
			})
		})
	})
}

func (s *State) renderDateDivider(c *ui.Context, label string, colors palette) {
	ui.Row(c).
		FillWidth().
		AlignItems(ui.Center).
		Gap(10).
		Padding(2, 0).
		Children(func() {
			ui.Box(c).Grow(1).Height(1).Background(colors.Line)
			ui.Text(c, label).
				FontSize(11.5).
				TextColor(colors.Text3).
				FontFeatures("tnum").
				NoWrap()
			ui.Box(c).Grow(1).Height(1).Background(colors.Line)
		})
}

func (s *State) renderHistoryMessage(c *ui.Context, msg model.HistoryMessage, segOrdinal int, maxBubbleW float32, colors palette, mdOpts *markdown.Options, enqueue func(model.Command)) {
	switch msg.Kind {
	case model.MessageKindSegment:
		s.renderSegmentDivider(c, msg, segOrdinal, colors)
		return
	case model.MessageKindReminder:
		s.renderReminderStreamCard(c, msg, colors, enqueue)
		return
	case model.MessageKindError:
		s.renderErrorStreamRow(c, msg, colors, enqueue)
		return
	}

	fontSize := float32(model.ClampFontSize(s.config.FontSize))
	fontStack := resolveChatFontStack(s.config.FontFamily)

	switch msg.Speaker {
	case model.SpeakerMaster:
		// Keep the master’s messages visually separate from borderless replies.
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			ui.Column(c).
				MaxWidth(maxBubbleW).
				Padding(9, 13).
				Radius(14, 14, 4, 14).
				Background(colors.Bubble).
				Children(func() {
					ui.Text(c, msg.Text).
						Font(fontStack).
						FontSize(fontSize).
						LineHeight(1.6).
						TextColor(colors.Text).
						Selectable()
				})
		})

	case model.SpeakerSystem:
		ui.Row(c).FillWidth().Justify(ui.Center).Padding(2, 12).Children(func() {
			ui.Text(c, msg.Text).
				FontSize(12).
				TextColor(colors.Text3)
		})

	default:
		// Dorothy reply: optional thinking block + borderless markdown + optional collapsed tool receipt.
		msgKey := msg.ID
		if msgKey == "" {
			msgKey = fmt.Sprintf("dot-%d", msg.Timestamp.UnixNano())
		}
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			if strings.TrimSpace(msg.Thought) != "" {
				s.renderThinkingBlock(c, msgKey, msg.Thought, msg.ThoughtSeconds, false, colors)
			}
			if strings.TrimSpace(msg.Text) != "" {
				s.deepViewStreaming = false
				s.deepViewMsgKey = msgKey
				s.deepViewMsgSegmentID = msg.SegmentID
				s.deepViewBlockOrdinal = 0
				markdown.View(c, msg.Text, mdOpts)
			}
			if len(msg.Tools) > 0 || strings.TrimSpace(msg.ResultSummary) != "" {
				s.renderToolActivityCard(c, msgKey, msg.Tools, msg.ResultSummary, false, colors)
			}
		})
	}
}

func (s *State) renderStreamingReply(c *ui.Context, colors palette, mdOpts *markdown.Options) {
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		if strings.TrimSpace(s.StreamingThought) != "" {
			s.renderThinkingBlock(c, streamDisclosureKey, s.StreamingThought, s.streamingThoughtSecondsLocked(), s.streamingThoughtInProgressLocked(), colors)
		}

		if len(s.StreamingPlan) > 0 {
			s.renderPlanCard(c, s.StreamingPlan, colors)
		}

		if len(s.StreamingTools) > 0 {
			s.renderToolActivityCard(c, streamDisclosureKey, s.StreamingTools, "", true, colors)
		} else if s.StreamingText == "" && strings.TrimSpace(s.StreamingThought) == "" && len(s.StreamingPlan) == 0 {
			activity := strings.TrimSpace(s.ActiveToolTitle)
			if activity == "" {
				activity = "桃乐丝思考中…"
			}
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Gap(6).
				Padding(6, 10).
				Radius(10).
				Background(colors.AccentSoft).
				Border(1, colors.Accent.Alpha(0.18)).
				Children(func() {
					uiPulseDot(c, colors.Accent, 6, true)
					ui.Text(c, activity).FontSize(12).FontWeight(500).TextColor(colors.Text).MinWidth(0).MaxLines(1).Ellipsis("…")
				})
		}

		if s.StreamingText != "" {
			s.ensureActiveStreamTurnLocked()
			s.deepViewStreaming = true
			s.deepViewMsgKey = streamDisclosureKey
			s.deepViewMsgSegmentID = s.activeStreamSegment
			s.deepViewBlockOrdinal = 0
			markdown.Stream(c, s.StreamingText, mdOpts)
		}
	})
}

func (s *State) renderComposer(c *ui.Context, colors palette, sb SidebarSnapshot, enqueue func(model.Command), deferAction func(func())) {
	busy := s.status.Busy || s.streamingActive
	winW, winH := c.Size()
	agentName, modelName := s.currentAgentChipPartsLocked()
	pickerOpen := s.activeOverlay == OverlayAgentPicker

	ui.Column(c).
		FillWidth().
		Padding(6, 12, 12, 12).
		Gap(WorkbenchSpaceSM).
		Background(colors.Canvas).
		Shrink(0).
		Children(func() {
			s.renderBackgroundForkStrip(c, colors, sb, deferAction)

			card := ui.Column(c.Key("composer-card")).
				FillWidth().
				Background(colors.Surface).
				Radius(18).
				Padding(12, 9, 9, 12).
				Gap(8).
				Transition(uiColorTransition)

			if !colors.Dark {
				card.
					Shadow(0, 1, 2, 0, ui.Hex("#2B2127").Alpha(0.04)).
					Shadow(0, 6, 18, 0, colors.ShadowSoft)
			}

			borderCol := colors.LineStrong
			if dropped := card.DroppedFiles(); len(dropped) > 0 {
				s.addAttachmentsLocked(dropped, "")
			}
			if card.FileDragOver() {
				borderCol = colors.Accent
			}
			card.Children(func() {
				if sb.ActiveSelection != nil || sb.PendingDraftQuote != nil {
					s.renderWorkbenchSelectionChip(c, colors, sb)
				}
				if strings.TrimSpace(s.steeringForkID) != "" {
					s.renderSteeringTargetChip(c, colors)
				}
				if s.pendingDeepViewDraft != nil {
					s.renderPendingDeepViewDraftBar(c, colors)
				}
				if len(s.attachments) > 0 {
					ui.Scroll(c.Key("composer-paths")).FillWidth().MaxHeight(64).Children(func() {
						ui.Row(c).
							FillWidth().
							Wrap().
							Gap(6).
							Padding(0, 6, 6, 0).
							Children(func() {
								atts := make([]ComposerAttachment, len(s.attachments))
								copy(atts, s.attachments)
								for i, att := range atts {
									item := att
									ic := iconFile
									switch item.Kind {
									case attachImage:
										ic = iconImage
									case attachFolder:
										ic = iconFolder
									}
									base := filepath.Base(item.Path)
									tooltip := item.Path
									if item.Kind == attachExternal {
										base = strings.TrimSpace(item.Title)
										if base == "" {
											base = strings.TrimSpace(item.Preview)
										}
										if base == "" {
											base = item.SourceOrigin
										}
										if item.SourceOrigin != "" {
											base = "外部 · " + base
										}
										tooltip = strings.TrimSpace(item.SourceOrigin + " " + item.Preview)
										if tooltip == "" {
											tooltip = base
										}
									} else {
										if base == "" || base == "." || base == string(filepath.Separator) {
											base = item.Path
										}
										if item.Kind == attachFolder {
											base += "/"
										}
									}
									ui.Row(c.Key(fmt.Sprintf("att-chip-%d", i))).
										Height(26).
										Padding(0, 4, 0, 8).
										Gap(5).
										AlignItems(ui.Center).
										Radius(7).
										Background(colors.Surface2).
										Border(1, colors.Line).
										Tooltip(tooltip).
										Children(func() {
											ui.Icon(c, ic).FontSize(13).TextColor(colors.Text2).Shrink(0)
											ui.Text(c, truncateRunes(base, 24)).MaxWidth(winW - 126).MaxLines(1).Ellipsis("…").
												FontSize(12).
												TextColor(colors.Text)
											rm := ui.ButtonBase(c.Key(fmt.Sprintf("att-rm-%d", i))).
												Size(18, 18).
												Radius(5).
												Center().
												Label("移除附件 " + base).
												Cursor(ui.CursorPointer)
											rmFg := colors.Text3
											if rm.Hovered() {
												rm.Background(colors.Hover)
												rmFg = colors.Text
											}
											rm.Children(func() {
												ui.Icon(c, iconX).FontSize(11).TextColor(rmFg)
											})
											if rm.Clicked() {
												if item.Kind == attachExternal && item.ID != "" {
													s.removeAttachmentByIDLocked(item.ID)
												} else {
													s.removeAttachmentLocked(item.Path)
												}
											}
										})
								}
							})
					})
				}

				placeholder := "给桃乐丝发消息…"
				if busy {
					placeholder = "继续输入，发送后排队…"
				}
				lines := 6
				if winH < 650 {
					lines = 4
					if s.reminderBanner != "" || s.errorBanner != "" {
						lines = 2
					}
				}
				area := ui.TextAreaBase(c.Key("chat-composer"), &s.chatInput).
					Label("给 Dorothy 的消息").
					Placeholder(placeholder).
					FillWidth().
					Padding(0, 6, 0, 2).
					FontSize(float32(model.ClampFontSize(s.config.FontSize))).
					LineHeight(1.5).
					TextColor(colors.Text).
					Lines(1, lines).MinHeight(30).
					AutoFocus()

				if s.restoreComposerFocus {
					s.restoreComposerFocus = false
					area.Focus()
				}
				if area.Focused() && !card.FileDragOver() {
					borderCol = colors.Accent.Alpha(0.52)
				}

				area.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods != 0 {
						return false
					}
					if s.executeDesktopSubmit(k.Text(), true) {
						k.SetText("")
					}
					return true
				})

				canSend := strings.TrimSpace(s.chatInput) != "" || len(s.attachments) > 0 || sb.PendingDraftQuote != nil
				if s.status.PendingQueue > 0 || len(s.attachments) > 2 {
					ui.Row(c).FillWidth().Gap(12).Children(func() {
						if s.status.PendingQueue > 0 {
							queueLbl := fmt.Sprintf("排队中 · %d 项", s.status.PendingQueue)
							queueCol := colors.Accent
							if s.isModelUnavailableLocked() {
								queueLbl = fmt.Sprintf("已安全落盘 · 待模型恢复后处理（保留原话 · %d 项）", s.status.PendingQueue)
								queueCol = colors.Warning
							}
							ui.Text(c, queueLbl).FontSize(11.5).TextColor(queueCol)
						}
						if len(s.attachments) > 2 {
							ui.Text(c, fmt.Sprintf("已附加 %d 个路径", len(s.attachments))).FontSize(11.5).TextColor(colors.Text2)
						}
					})
				}

				// Keep the model readable without squeezing out stop or send.
				ui.Row(c).
					FillWidth().
					AlignItems(ui.Center).
					Gap(4).
					Children(func() {
						chipLabel := agentName
						if !s.activeAgentInstalledLocked() {
							chipLabel = "选择 Agent"
						} else if modelName != "" {
							chipLabel += " · " + modelName
						}
						chipText := chipLabel
						if winW < 440 && modelName != "" && s.activeAgentInstalledLocked() {
							chipText = modelName
						}
						chip := ui.ButtonBase(c.Key("composer-agent-chip")).Background(colors.Surface2).Tooltip(chipLabel).
							Height(30).
							PaddingX(8).
							Gap(6).
							AlignItems(ui.Center).
							Cursor(ui.CursorPointer).
							Radius(8).
							Label("切换 Agent 与模型").
							Transition(uiColorTransition).
							Shrink(1).
							MinWidth(0)
						chipFg := colors.Text2
						if pickerOpen || chip.Hovered() || chip.Pressed() {
							chip.Background(colors.AccentSoft)
							chipFg = colors.Accent
						}
						chevIcon := iconChevronDown
						if pickerOpen {
							chevIcon = iconChevronUp
						}
						chip.Children(func() {
							ui.Icon(c, iconCPU).FontSize(14).TextColor(colors.Accent).Shrink(0)
							ui.Text(c, chipText).FontSize(12).FontWeight(500).TextColor(chipFg).
								MaxLines(1).Ellipsis("…").Shrink(1).MinWidth(0)
							ui.Icon(c, chevIcon).FontSize(14).TextColor(colors.Text3).Shrink(0)
						})
						if chip.Clicked() {
							s.openPickerLocked(enqueue)
						}

						ui.Spacer(c)

						// Path-based attachment pickers: model reads these paths via tools.
						if uiIconButton(c, "attach-image", "添加图片路径", iconImage, iconBtnSmall, colors, false).Clicked() {
							if controls := s.windowControls; controls != nil && controls.PickImages != nil {
								deferAction(func() {
									controls.PickImages(func(paths []string) {
										s.AddAttachments(paths, attachImage)
									})
								})
							}
						}
						if uiIconButton(c, "attach-file", "添加文件路径", iconPaperclip, iconBtnSmall, colors, false).Clicked() {
							if controls := s.windowControls; controls != nil && controls.PickFiles != nil {
								deferAction(func() {
									controls.PickFiles(func(paths []string) {
										s.AddAttachments(paths, "")
									})
								})
							}
						}
						if uiIconButton(c, "attach-folder", "添加文件夹路径", iconFolder, iconBtnSmall, colors, false).Clicked() {
							if controls := s.windowControls; controls != nil && controls.PickFolder != nil {
								deferAction(func() {
									controls.PickFolder(func(paths []string) {
										s.AddAttachments(paths, attachFolder)
									})
								})
							}
						}

						if busy {
							stopBtn := ui.ButtonBase(c.Key("chat-cancel")).
								Size(32, 32).
								Radius(16).
								Center().
								Label("停止").
								Tooltip("停止").
								Cursor(ui.CursorPointer).
								Background(colors.Text).
								Transition(uiColorTransition).
								Shrink(0)
							if stopBtn.Hovered() {
								stopBtn.Opacity(0.88)
							}
							stopBtn.Children(func() {
								ui.Icon(c, iconSquare).FontSize(12).TextColor(colors.Canvas)
							})
							if stopBtn.Clicked() {
								enqueue(model.Command{Kind: model.CmdCancelTurn})
							}
						}
						if !busy || canSend {
							sendLabel := "发送"
							if busy {
								sendLabel = "排队发送"
							}
							sendBtn := ui.ButtonBase(c.Key("chat-send")).
								Size(32, 32).
								Radius(16).
								Center().
								Label(sendLabel).
								Tooltip(sendLabel + " (Enter) · Shift+Enter 换行").
								Cursor(ui.CursorPointer).
								Transition(uiColorTransition).
								Disabled(!canSend).
								Shrink(0)
							bg, fg := colors.Surface2, colors.Text3
							if canSend {
								bg, fg = colors.Accent, colors.OnAccent
								if sendBtn.Hovered() || sendBtn.Pressed() {
									bg = colors.AccentHover
								}
							}
							sendBtn.Background(bg).Children(func() {
								ui.Icon(c, iconArrowUp).FontSize(16).TextColor(fg)
							})
							if sendBtn.Clicked() && canSend {
								draft := s.chatInput
								deferAction(func() {
									s.executeDesktopSubmit(draft, true)
								})
							}
						}
					})
			})
			card.Border(1, borderCol)
		})
}

// Both Enter and the toolbar submit the same draft, including path-only messages
// and explicitly attached provenance-tagged side-view quotes.
// The core serializes new messages behind an active turn.
func (s *State) takeMessageLocked(text string) (model.Command, bool) {
	if s.activeOverlay != OverlayNone {
		return model.Command{}, false
	}
	text = strings.TrimSpace(text)
	var quote *ViewSelectionRef
	if s.sidebar != nil {
		quote = s.sidebar.TakePendingDraftQuote()
	}
	if text == "" && len(s.attachments) == 0 && quote == nil {
		return model.Command{}, false
	}
	composed := s.composeOutgoingMessageLocked(text)
	if strings.TrimSpace(s.steeringForkID) != "" && composed != "" {
		composed = fmt.Sprintf("[插话引导 · %s] %s", strings.TrimSpace(s.steeringForkID), composed)
	}
	if quote != nil {
		if composed != "" {
			composed = quote.FormatQuote() + "\n\n" + composed
		} else {
			composed = quote.FormatQuote()
		}
	}
	cmd := model.Command{Kind: model.CmdSendMessage, Text: composed}
	s.chatInput = ""
	s.steeringForkID = ""
	s.steeringForkTitle = ""
	s.pendingDeepViewDraft = nil
	s.attachments = nil
	s.dismissedWelcome = true
	s.chatFollowEnd = true
	s.chatScrollSavedRow = -1
	s.chatList.FollowEnd = true
	s.chatList.ScrollToEnd()
	return cmd, true
}

func (s *State) activeAgreementsLocked() []model.Agreement {
	var out []model.Agreement
	for _, a := range s.agreements {
		if a.Active {
			out = append(out, a)
		}
	}
	return out
}

func (s *State) activeCognitionsLocked() []model.Cognition {
	var out []model.Cognition
	for _, c := range s.cognitions {
		if c.Active {
			out = append(out, c)
		}
	}
	return out
}

func (s *State) activeReminderCountLocked() int {
	n := 0
	for _, r := range s.reminders {
		if r.Status == model.ReminderActive {
			n++
		}
	}
	return n
}
