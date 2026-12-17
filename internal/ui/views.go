package ui

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"dorothy/internal/model"
)

type chatRowKind int

const (
	chatRowDate chatRowKind = iota
	chatRowMessage
	chatRowStreaming
)

type chatDisplayRow struct {
	kind      chatRowKind
	key       string
	dateLabel string
	msg       model.HistoryMessage
}

// Render builds Dorothy's immediate-mode vertical companion interface for one frame.
func (s *State) Render(c *ui.Context) {
	s.mu.Lock()

	dark := resolveDarkMode(s.config.Theme, c)
	colors := paletteFor(dark)
	s.md.Theme = buildMarkdownTheme(colors)

	var pending []model.Command
	enqueue := func(cmd model.Command) {
		pending = append(pending, cmd)
	}

	ui.Themed(c, buildDorothyTheme(dark)).Fill().Background(colors.Canvas).Children(func() {
		ui.Column(c).Fill().Background(colors.Canvas).Children(func() {
			s.renderHeaderBar(c, colors)
			s.renderInlineBanners(c, colors)
			s.renderChatStream(c, colors, &s.md, enqueue)
			s.renderComposer(c, colors, enqueue)
		})

		s.renderActiveOverlay(c, colors, enqueue)
	})

	s.mu.Unlock()
	s.sendCommands(pending)
}

func (s *State) renderHeaderBar(c *ui.Context, colors palette) {
	busy := s.status.Busy || s.streamingActive || s.status.AgentStarting
	hasActiveReminder := s.activeReminderCountLocked() > 0

	ui.Row(c).
		FillWidth().
		Height(42).
		Background(colors.Canvas).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Border.Alpha(0.7)).
		DragWindow().
		Padding(0, 10, 0, 16).
		Gap(6).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			// Left: clean "Dot" wordmark + subtle warm pulse dot ONLY while busy
			ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
				ui.Text(c, "Dot").FontSize(14).Bold().TextColor(colors.Text).NoWrap()
				if busy {
					uiPulseDot(c, colors.Accent, 6, true)
				}
			})

			ui.Spacer(c)

			// Right: 3 quiet muted ghost triggers + minimal window controls
			ui.Row(c).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
				if uiGhostButton(c, "hdr-memory", "记忆", colors, s.activeOverlay == OverlayMemory, false).Clicked() {
					if s.activeOverlay == OverlayMemory {
						s.activeOverlay = OverlayNone
					} else {
						s.activeOverlay = OverlayMemory
					}
				}
				if uiGhostButton(c, "hdr-reminders", "提醒", colors, s.activeOverlay == OverlayReminders, hasActiveReminder).Clicked() {
					if s.activeOverlay == OverlayReminders {
						s.activeOverlay = OverlayNone
					} else {
						s.activeOverlay = OverlayReminders
					}
				}
				if uiGhostButton(c, "hdr-settings", "设置", colors, s.activeOverlay == OverlaySettings, false).Clicked() {
					if s.activeOverlay == OverlaySettings {
						s.activeOverlay = OverlayNone
					} else {
						s.activeOverlay = OverlaySettings
						s.settingsSaved = ""
					}
				}
			})

			ui.Box(c).Width(4).Shrink(0)
			uiWindowButtons(c, s.windowControls, colors)
		})
}

func (s *State) renderInlineBanners(c *ui.Context, colors palette) {
	if s.reminderBanner != "" {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(10).
			Padding(8, 16).
			Background(colors.AccentSoft).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Border).
			Shrink(0).
			Children(func() {
				ui.Text(c, s.reminderBanner).FontSize(12.5).TextColor(colors.Text).Grow(1)
				if uiQuietAction(c, "dismiss-reminder", "知道了", colors, false).Clicked() {
					s.reminderBanner = ""
				}
			})
	}
	if s.errorBanner != "" {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(10).
			Padding(8, 16).
			Background(colors.DangerSoft).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Border).
			Shrink(0).
			Children(func() {
				ui.Text(c, s.errorBanner).FontSize(12.5).TextColor(colors.Danger).Grow(1)
				if uiQuietAction(c, "dismiss-error", "关闭", colors, true).Clicked() {
					s.errorBanner = ""
				}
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
	maxBubbleW := winW * 0.82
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
			s.renderHistoryMessage(c, row.msg, maxBubbleW, colors, mdOpts)
		case chatRowStreaming:
			s.renderStreamingReply(c, colors, mdOpts)
		}
	}).Grow(1).FillWidth().Padding(14, 18, 16, 18).Gap(16)
}

func (s *State) renderEmptyChatState(c *ui.Context, colors palette, enqueue func(model.Command)) {
	installed := s.installedAgentsLocked()
	activeMissing := !s.activeAgentInstalledLocked()

	ui.Column(c).
		Grow(1).
		FillWidth().
		Center().
		Padding(24, 28).
		Gap(14).
		Children(func() {
			ui.Text(c, "有什么需要我办的？").
				FontSize(16).
				Bold().
				TextColor(colors.Text)

			if activeMissing && len(installed) > 0 {
				ui.Column(c).
					FillWidth().
					MaxWidth(340).
					AlignItems(ui.Center).
					Gap(10).
					Margin(6, 0, 0, 0).
					Children(func() {
						ui.Text(c, "本机检测到以下可用 Agent，点一下即可切换").
							FontSize(12).
							TextColor(colors.TextMuted)
						ui.Row(c).
							Wrap().
							Justify(ui.Center).
							Gap(6).
							Children(func() {
								for _, ag := range installed {
									agent := ag
									if uiChoicePill(c, "empty-pick-"+agent.ID, compactAgentName(agent.Name), false, colors).Clicked() {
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
		Justify(ui.Center).
		Padding(4, 0, 2, 0).
		Children(func() {
			ui.Text(c, label).
				FontSize(11.5).
				TextColor(colors.TextDim).
				NoWrap()
		})
}

func (s *State) renderHistoryMessage(c *ui.Context, msg model.HistoryMessage, maxBubbleW float32, colors palette, mdOpts *markdown.Options) {
	switch msg.Speaker {
	case model.SpeakerMaster:
		// Right-aligned soft neutral rounded bubble — NO border, NO "主人" label, NO loud timestamp
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			ui.Column(c).
				MaxWidth(maxBubbleW).
				Padding(10, 14).
				Radius(14).
				Background(colors.SurfaceSoft).
				Children(func() {
					ui.Text(c, msg.Text).
						FontSize(13.5).
						LineHeight(1.52).
						TextColor(colors.Text).
						Selectable()
				})
		})

	case model.SpeakerSystem:
		ui.Row(c).FillWidth().Justify(ui.Center).Padding(2, 12).Children(func() {
			ui.Text(c, msg.Text).
				FontSize(12).
				TextColor(colors.TextDim)
		})

	default:
		// Dot reply: BORDERLESS editorial markdown directly on Canvas
		ui.Column(c).FillWidth().Children(func() {
			markdown.View(c, msg.Text, mdOpts)
		})
	}
}

func (s *State) renderStreamingReply(c *ui.Context, colors palette, mdOpts *markdown.Options) {
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		activity := strings.TrimSpace(s.ActiveToolTitle)
		if activity == "" && s.StreamingText == "" {
			activity = "正在思考…"
		}
		if activity != "" {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				uiPulseDot(c, colors.Accent, 5, true)
				ui.Text(c, activity).FontSize(12).TextColor(colors.TextMuted)
			})
		}
		if s.StreamingText != "" {
			markdown.Stream(c, s.StreamingText, mdOpts)
		}
	})
}

func (s *State) renderComposer(c *ui.Context, colors palette, enqueue func(model.Command)) {
	busy := s.status.Busy || s.streamingActive
	trimmed := strings.TrimSpace(s.chatInput)
	agentChipLabel := s.currentAgentChipLabelLocked()

	ui.Column(c).
		FillWidth().
		Padding(4, 14, 14, 14).
		Background(colors.Canvas).
		Shrink(0).
		Children(func() {
			card := ui.Column(c.Key("composer-card")).
				FillWidth().
				Background(colors.Surface).
				Radius(14).
				Shadow(0, 4, 16, 0, composerShadow(colors.Dark)).
				Padding(10, 12, 8, 12).
				Gap(6)

			borderCol := colors.Border
			if card.Hovered() {
				borderCol = colors.BorderFocus
			}
			card.Border(1, borderCol)

			card.Children(func() {
				// Top: borderless auto-growing multi-line TextArea
				area := ui.TextAreaBase(c.Key("chat-composer"), &s.chatInput).
					Placeholder("说点什么…").
					FillWidth().
					FontSize(13.5).
					TextColor(colors.Text).
					MinHeight(24).
					MaxHeight(132).
					AutoFocus()

				if area.Focused() {
					card.Border(1, colors.BorderFocus)
				}

				area.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods != 0 {
						return false
					}
					text := strings.TrimSpace(k.Text())
					if text == "" {
						return true
					}
					k.SetText("")
					s.mu.Lock()
					s.chatInput = ""
					s.mu.Unlock()
					s.sendCommands([]model.Command{{
						Kind: model.CmdSendMessage,
						Text: text,
					}})
					return true
				})

				// Bottom subtle utility row inside the same card
				ui.Row(c).
					FillWidth().
					Height(30).
					AlignItems(ui.Center).
					Justify(ui.SpaceBetween).
					Gap(8).
					Children(func() {
						// Left: compact quiet Agent & Model trigger
						chip := ui.ButtonBase(c.Key("composer-agent-chip")).
							PaddingX(7).
							PaddingY(4).
							Gap(4).
							AlignItems(ui.Center).
							Cursor(ui.CursorPointer).
							Radius(7).
							Transition(uiColorTransition).
							Shrink(1).
							MinWidth(0)
						chipFg := colors.TextMuted
						if chip.Hovered() || chip.Pressed() {
							chip.Background(colors.SurfaceHover)
							chipFg = colors.Text
						}
						chip.Children(func() {
							ui.Text(c, agentChipLabel+" ▾").
								FontSize(12).
								TextColor(chipFg).
								MaxLines(1).
								Ellipsis("…").
								Shrink(1).
								MinWidth(0)
						})
						if chip.Clicked() {
							s.activeOverlay = OverlayAgentPicker
							s.pickerAgentID = s.activeAgentIDLocked()
							s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
							s.triggerLazyProbeLocked(s.pickerAgentID, enqueue)
						}

						// Right: compact pill Send / Stop button
						if busy {
							stopBtn := ui.ButtonBase(c.Key("chat-cancel")).
								PaddingX(12).
								PaddingY(4.5).
								AlignItems(ui.Center).
								Cursor(ui.CursorPointer).
								Radius(14).
								Transition(uiColorTransition).
								Shrink(0)
							stopBg := colors.SurfaceSoft
							if stopBtn.Hovered() || stopBtn.Pressed() {
								stopBg = colors.SurfaceHover
							}
							stopBtn.Background(stopBg).Border(1, colors.Border).Children(func() {
								ui.Text(c, "停止").FontSize(12).TextColor(colors.Text).NoWrap()
							})
							if stopBtn.Clicked() {
								enqueue(model.Command{Kind: model.CmdCancelTurn})
							}
						} else {
							canSend := trimmed != ""
							sendBtn := ui.ButtonBase(c.Key("chat-send")).
								PaddingX(13).
								PaddingY(4.5).
								AlignItems(ui.Center).
								Cursor(ui.CursorPointer).
								Radius(14).
								Transition(uiColorTransition).
								Disabled(!canSend).
								Shrink(0)

							bg := colors.SurfaceSoft
							fg := colors.TextDim
							if canSend {
								bg = colors.Accent
								fg = colors.AccentText
								if sendBtn.Hovered() || sendBtn.Pressed() {
									bg = colors.AccentHover
								}
							}
							sendBtn.Background(bg).Children(func() {
								ui.Text(c, "发送").FontSize(12).TextColor(fg).NoWrap()
							})
							if sendBtn.Clicked() && canSend {
								s.chatInput = ""
								enqueue(model.Command{
									Kind: model.CmdSendMessage,
									Text: trimmed,
								})
							}
						}
					})
			})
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
