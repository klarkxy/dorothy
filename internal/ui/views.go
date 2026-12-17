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

	dark := resolveDarkMode(s.config.Theme, c)
	colors := paletteFor(dark)
	fontSize := float32(model.ClampFontSize(s.config.FontSize))
	fontStack := resolveChatFontStack(s.config.FontFamily)
	s.md.Theme = buildMarkdownTheme(colors, fontSize, fontStack)
	if s.config.EnableDeepUI {
		if s.deepView == nil {
			s.deepView = newDeepViewStore()
		}
		s.deepView.workspaceDir = s.config.WorkspaceDir
		s.md.Code = map[string]func(*ui.Context, *markdown.CodeBlockView){
			"deepui": func(mc *ui.Context, b *markdown.CodeBlockView) {
				cardKey := fmt.Sprintf("%s#dv-%d", s.deepViewMsgKey, b.Index)
				renderDeepUICard(mc, s.deepView, cardKey, b.Code(), b.Open, colors, func(draft string) {
					s.chatInput = draft
				})
			},
		}
	} else {
		s.md.Code = nil
	}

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

	ui.Themed(c, buildDorothyTheme(dark, fontSize, fontStack)).Fill().Background(colors.Canvas).Children(func() {
		switch s.activeOverlay {
		case OverlayMemory:
			s.renderMemoryPage(c, colors, enqueue)
		case OverlayReminders:
			s.renderRemindersPage(c, colors, enqueue)
		case OverlaySettings:
			s.renderSettingsPage(c, colors, enqueue)
		default:
			ui.Column(c).Fill().Background(colors.Canvas).Children(func() {
				s.renderHeaderBar(c, colors)
				s.renderInlineBanners(c, colors, enqueue)
				s.renderChatStream(c, colors, &s.md, enqueue)
				s.renderComposer(c, colors, enqueue, deferAction)
			})

			if s.activeOverlay == OverlayAgentPicker {
				s.renderAgentPickerPopover(c, colors, enqueue)
			}
		}
	})

	s.mu.Unlock()
	s.sendCommands(pending)
	for _, fn := range postUnlock {
		fn()
	}
}

func (s *State) renderHeaderBar(c *ui.Context, colors palette) {
	busy := s.status.Busy || s.streamingActive || s.status.AgentStarting
	remCount := s.activeReminderCountLocked()

	presenceText := "在 · " + s.activeAgentDisplayNameLocked()
	presenceDot := colors.Success
	presenceFg := colors.Text3
	if busy {
		presenceDot = colors.Accent
		presenceFg = colors.Text2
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
				uiDotAvatar(c, 28)
				ui.Column(c).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, "桃乐丝").
						Font(fontDisplay).
						FontSize(15).
						FontWeight(600).
						LineHeight(1.25).
						TextColor(colors.Text).
						NoWrap()
					ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
						uiDot(c, presenceDot, 6)
						ui.Text(c, presenceText).
							FontSize(11.5).
							LineHeight(1.3).
							TextColor(presenceFg).
							MaxLines(1).
							Ellipsis("…")
					})
				})
			})

			// Right: icon buttons (记忆 / 提醒 with count badge / 设置) + vsep + window controls
			if uiIconButton(c, "hdr-memory", "记忆", iconBookOpen, iconBtnBar, colors, false).Clicked() {
				s.activeOverlay = OverlayMemory
			}

			ui.Box(c).Size(32, 32).Shrink(0).Children(func() {
				if uiIconButton(c, "hdr-reminders", "提醒", iconBell, iconBtnBar, colors, false).Clicked() {
					s.activeOverlay = OverlayReminders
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

			if uiIconButton(c, "hdr-settings", "设置", iconSettings, iconBtnBar, colors, false).Clicked() {
				s.activeOverlay = OverlaySettings
				s.settingsSaved = ""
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
						ui.Text(c, s.reminderBanner).
							FontSize(13.5).
							LineHeight(1.5).
							TextColor(colors.Text)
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
					ui.Text(c, s.errorBanner).FontSize(12.5).TextColor(colors.Danger).Grow(1)
					if uiButton(c, "dismiss-error", "关闭", nil, btnGhost, colors, false).Clicked() {
						s.errorBanner = ""
					}
				})
		})
	}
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

	s.chatList.FollowEnd = true
	s.chatList.Key = func(i int) any {
		if i >= 0 && i < len(rows) {
			return rows[i].key
		}
		return i
	}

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
	}).Grow(1).FillWidth().Padding(16, 18, 8, 18).Gap(18)
}

func (s *State) renderEmptyChatState(c *ui.Context, colors palette, enqueue func(model.Command)) {
	installed := s.installedAgentsLocked()
	activeMissing := !s.activeAgentInstalledLocked()

	ui.Column(c).
		Grow(1).
		FillWidth().
		Justify(ui.Center).
		AlignItems(ui.Center).
		Padding(24, 28, 36, 28).
		Gap(12).
		Children(func() {
			uiDotAvatar(c, 64)

			greeting := "我是桃乐丝。"
			if addr := model.NormalizeAddress(s.config.Address); addr != "" && addr != model.DefaultAddress {
				greeting = "你好，" + addr + "，我是桃乐丝。"
			}
			ui.Text(c, greeting).
				Font(fontDisplay).
				FontSize(20).
				FontWeight(600).
				LineHeight(1.35).
				TextColor(colors.Text)

			ui.Text(c, "直接把要推进的事交给我吧。").
				FontSize(13).
				LineHeight(1.5).
				TextColor(colors.Text2)

			if activeMissing && len(installed) > 0 {
				ui.Column(c).
					FillWidth().
					AlignItems(ui.Center).
					Gap(8).
					Margin(6, 0, 0, 0).
					Children(func() {
						ui.Text(c, "本机检测到以下可用 Agent，点一下即可切换").
							FontSize(12).
							TextColor(colors.Text3)
						ui.Row(c).
							FillWidth().
							Wrap().
							Justify(ui.Center).
							Gap(6).
							Children(func() {
								for _, ag := range installed {
									agent := ag
									if uiQChip(c, "empty-pick-"+agent.ID, compactAgentName(agent.Name), nil, false, colors).Clicked() {
										next := s.config.Harness
										next.Kind = model.HarnessKind(agent.ID)
										next.Model = ""
										enqueue(model.Command{
											Kind:    model.CmdSwitchHarness,
											Harness: &next,
										})
									}
								}
							})
					})
			}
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
		// Right-aligned soft warm paper bubble with asymmetric 14/14/4/14 radius.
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
				s.deepViewMsgKey = msgKey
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
					ui.Text(c, activity).FontSize(12).FontWeight(500).TextColor(colors.Text).NoWrap()
				})
		}

		if s.StreamingText != "" {
			s.deepViewMsgKey = streamDisclosureKey
			markdown.Stream(c, s.StreamingText, mdOpts)
		}
	})
}

func (s *State) renderComposer(c *ui.Context, colors palette, enqueue func(model.Command), deferAction func(func())) {
	busy := s.status.Busy || s.streamingActive
	trimmed := strings.TrimSpace(s.chatInput)
	agentName, modelName := s.currentAgentChipPartsLocked()
	pickerOpen := s.activeOverlay == OverlayAgentPicker

	ui.Column(c).
		FillWidth().
		Padding(6, 12, 12, 12).
		Background(colors.Canvas).
		Shrink(0).
		Children(func() {
			card := ui.Column(c.Key("composer-card")).
				FillWidth().
				Background(colors.Surface).
				Radius(14).
				Padding(10, 8, 8, 14).
				Gap(2).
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
				if len(s.attachments) > 0 {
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
								if base == "" || base == "." || base == string(filepath.Separator) {
									base = item.Path
								}
								if item.Kind == attachFolder {
									base += "/"
								}
								ui.Row(c.Key(fmt.Sprintf("att-chip-%d", i))).
									Height(26).
									Padding(0, 4, 0, 8).
									Gap(5).
									AlignItems(ui.Center).
									Radius(7).
									Background(colors.Surface2).
									Border(1, colors.Line).
									Tooltip(item.Path).
									Children(func() {
										ui.Icon(c, ic).FontSize(13).TextColor(colors.Text2).Shrink(0)
										ui.Text(c, truncateRunes(base, 24)).
											FontSize(12).
											TextColor(colors.Text).
											NoWrap()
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
											s.removeAttachmentLocked(item.Path)
										}
									})
							}
						})
				}

				area := ui.TextAreaBase(c.Key("chat-composer"), &s.chatInput).
					Label("给 Dorothy 的消息").
					Placeholder("向桃乐丝交代需求…").
					FillWidth().
					Padding(0, 6, 0, 0).
					FontSize(13.5).
					LineHeight(1.5).
					TextColor(colors.Text).
					MinHeight(34).
					MaxHeight(132).
					AutoFocus()

				if area.Focused() {
					borderCol = colors.Accent
				}

				area.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods != 0 {
						return false
					}
					text := strings.TrimSpace(k.Text())
					s.mu.Lock()
					if text == "" && len(s.attachments) == 0 {
						s.mu.Unlock()
						return true
					}
					outgoing := s.composeOutgoingMessageLocked(text)
					s.chatInput = ""
					s.attachments = nil
					s.dismissedWelcome = true
					s.mu.Unlock()
					k.SetText("")
					s.sendCommands([]model.Command{{
						Kind: model.CmdSendMessage,
						Text: outgoing,
					}})
					return true
				})

				// Bottom bar: agent chip + path pickers (image/file/folder) + round 32px send/stop button
				ui.Row(c).
					FillWidth().
					AlignItems(ui.Center).
					Gap(4).
					Children(func() {
						chip := ui.ButtonBase(c.Key("composer-agent-chip")).
							Height(28).
							PaddingX(6).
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
							chip.Background(colors.Hover)
							chipFg = colors.Text
						}
						chevIcon := iconChevronDown
						if pickerOpen {
							chevIcon = iconChevronUp
						}
						chip.Children(func() {
							ui.Icon(c, iconCPU).FontSize(14).TextColor(chipFg).Shrink(0)
							ui.Text(c, agentName).FontSize(12).TextColor(chipFg).NoWrap()
							if modelName != "" {
								ui.Text(c, "·").FontSize(12).TextColor(colors.Text3).NoWrap()
								ui.Text(c, modelName).
									Font(fontMono).
									FontSize(11.5).
									TextColor(colors.Text3).
									MaxLines(1).
									Ellipsis("…").
									Shrink(1).
									MinWidth(0)
							}
							ui.Icon(c, chevIcon).FontSize(14).TextColor(colors.Text3).Shrink(0)
						})
						if chip.Clicked() {
							if pickerOpen {
								s.activeOverlay = OverlayNone
							} else {
								s.activeOverlay = OverlayAgentPicker
								s.pickerAgentID = s.activeAgentIDLocked()
								s.pickerModelQuery = ""
								s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
								s.pickerShowAddCustom = false
								s.triggerLazyProbeLocked(s.pickerAgentID, enqueue)
							}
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
						} else {
							canSend := trimmed != "" || len(s.attachments) > 0
							sendBtn := ui.ButtonBase(c.Key("chat-send")).
								Size(32, 32).
								Radius(16).
								Center().
								Label("发送").
								Tooltip("发送").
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
								outgoing := s.composeOutgoingMessageLocked(trimmed)
								s.chatInput = ""
								s.attachments = nil
								s.dismissedWelcome = true
								enqueue(model.Command{
									Kind: model.CmdSendMessage,
									Text: outgoing,
								})
							}
						}
					})
			})
			card.Border(1, borderCol)
		})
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
