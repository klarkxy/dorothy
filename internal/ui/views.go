package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"dorothy/internal/model"
)

// Dorothy dark butler palette: deep slate-charcoal surfaces, crisp hairline
// borders, warm ivory text, and restrained brass-amber accents.
var (
	colBg              = ui.Hex("#0D1117")
	colRail            = ui.Hex("#11161F")
	colSurface         = ui.Hex("#161C27")
	colSurfaceRecessed = ui.Hex("#121721")
	colSurfaceHover    = ui.Hex("#1E2635")
	colSurfacePressed  = ui.Hex("#263042")
	colMasterBubble    = ui.Hex("#222A39")
	colMasterBorder    = ui.Hex("#3C3528")
	colDotBubble       = ui.Hex("#151B26")
	colBorder          = ui.Hex("#232C3C")
	colBorderStrong    = ui.Hex("#344156")
	colText            = ui.Hex("#F1ECE1")
	colTextMuted       = ui.Hex("#9AA6BA")
	colTextSubtle      = ui.Hex("#6F7C92")
	colAccent          = ui.Hex("#D9A14A")
	colAccentHover     = ui.Hex("#E5B25E")
	colAccentPressed   = ui.Hex("#C28C38")
	colAccentText      = ui.Hex("#12151C")
	colAccentSoft      = ui.RGBA(217, 161, 74, 0.14)
	colAccentBorder    = ui.RGBA(217, 161, 74, 0.38)
	colSuccess         = ui.Hex("#4ADE80")
	colSuccessSoft     = ui.RGBA(74, 222, 128, 0.14)
	colWarning         = ui.Hex("#F59E0B")
	colWarningSoft     = ui.RGBA(245, 158, 11, 0.16)
	colDanger          = ui.Hex("#F87171")
	colDangerSoft      = ui.RGBA(248, 113, 113, 0.14)
)

func buildDorothyTheme() *ui.Theme {
	t := *ui.DarkTheme()
	t.Dark = true
	t.Background = colBg
	t.Surface = colSurface
	t.SurfaceHover = colSurfaceHover
	t.SurfacePressed = colSurfacePressed
	t.Border = colBorder
	t.Text = colText
	t.TextMuted = colTextMuted
	t.Accent = colAccent
	t.AccentHover = colAccentHover
	t.AccentPressed = colAccentPressed
	t.AccentText = colAccentText
	t.InactiveAccent = colAccent.Alpha(0.75)
	t.Danger = colDanger
	t.Warning = colWarning
	t.Success = colSuccess
	t.Selection = colAccent.Alpha(0.28)
	t.Focus = colAccent
	t.Radius = 8
	t.Spacing = 4
	t.FontSize = 14
	return &t
}

// Render builds Dorothy's immediate-mode native desktop interface for one frame.
func (s *State) Render(c *ui.Context) {
	s.mu.Lock()
	if s.theme == nil {
		s.theme = buildDorothyTheme()
	}
	c.SetTheme(s.theme)

	var pending []model.Command
	enqueue := func(cmd model.Command) {
		pending = append(pending, cmd)
	}

	ui.Row(c).Fill().Background(colBg).AlignItems(ui.Stretch).Children(func() {
		s.renderNavRail(c)

		ui.Column(c).Grow(1).FillHeight().Background(colBg).Children(func() {
			s.renderBanners(c)

			switch s.selectedTab {
			case TabChat:
				s.renderChatView(c, enqueue)
			case TabMemory:
				s.renderMemoryView(c, enqueue)
			case TabReminders:
				s.renderRemindersView(c, enqueue)
			case TabSettings:
				s.renderSettingsView(c, enqueue)
			default:
				s.renderChatView(c, enqueue)
			}
		})
	})

	s.mu.Unlock()
	s.sendCommands(pending)
}

func (s *State) renderNavRail(c *ui.Context) {
	ui.Column(c).
		Width(180).
		FillHeight().
		Background(colRail).
		BorderWidth(0, 1, 0, 0).
		BorderColor(colBorder).
		Padding(20, 14).
		Gap(16).
		Children(func() {
			// Brand header
			ui.Column(c).Gap(6).Padding(0, 6).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Box(c).
						Size(28, 28).
						Radius(8).
						Background(colAccentSoft).
						Border(1, colAccentBorder).
						Center().
						Children(func() {
							ui.Text(c, "D").Bold().FontSize(14).TextColor(colAccent)
						})
					ui.Column(c).Gap(1).Children(func() {
						ui.Text(c, "Dorothy").Bold().FontSize(16).TextColor(colText)
						ui.Text(c, "桌面管家 · Dot").FontSize(11).TextColor(colTextSubtle)
					})
				})

				// Live status indicator (no segment/session IDs here per D8)
				statusColor := colSuccess
				statusLabel := "在线候命"
				if s.status.Busy || s.streamingActive {
					statusColor = colWarning
					statusLabel = "正在处理"
				} else if s.status.AgentStarting {
					statusColor = colWarning
					statusLabel = "正在唤醒"
				}

				harnessName := string(s.status.Harness)
				if harnessName == "" {
					harnessName = string(s.config.Harness.Kind)
				}
				if harnessName == "" {
					harnessName = string(model.HarnessClaude)
				}

				ui.Row(c).
					AlignItems(ui.Center).
					Gap(8).
					Margin(8, 0, 0, 0).
					Padding(7, 10).
					Radius(8).
					Background(colSurfaceRecessed).
					Border(1, colBorder).
					Children(func() {
						ui.Box(c).Size(8, 8).Radius(4).Background(statusColor)
						ui.Column(c).Gap(1).Children(func() {
							ui.Text(c, statusLabel).FontSize(12).Bold().TextColor(colText)
							ui.Text(c, harnessName).FontSize(11).TextColor(colTextMuted)
						})
					})
			})

			ui.Divider(c).Background(colBorder)

			// Primary navigation items
			navItems := []struct {
				tab   Tab
				label string
				badge string
			}{
				{TabChat, "对话", ""},
				{TabMemory, "记忆", countBadge(s.activeAgreementCountLocked() + s.activeCognitionCountLocked())},
				{TabReminders, "提醒", countBadge(s.activeReminderCountLocked())},
				{TabSettings, "设置", ""},
			}

			ui.Column(c).Gap(6).Children(func() {
				for _, item := range navItems {
					active := s.selectedTab == item.tab
					bg := ui.Transparent
					borderCol := ui.Transparent
					txtCol := colTextMuted
					if active {
						bg = colAccentSoft
						borderCol = colAccentBorder
						txtCol = colAccent
					}

					btn := ui.ButtonBase(c.Key("nav-" + string(item.tab))).
						FillWidth().
						Padding(10, 12).
						Radius(8).
						Background(bg).
						Border(1, borderCol).
						Justify(ui.SpaceBetween).
						AlignItems(ui.Center).
						Cursor(ui.CursorPointer)
					if btn.Hovered() && !active {
						btn.Background(colSurfaceHover)
					}
					btn.Children(func() {
						lbl := ui.Text(c, item.label).FontSize(14).TextColor(txtCol)
						if active {
							lbl.Bold()
						}
						if item.badge != "" {
							ui.Text(c, item.badge).
								FontSize(11).
								TextColor(colTextMuted).
								Padding(2, 6).
								Radius(10).
								Background(colSurface)
						}
					})
					if btn.Clicked() {
						s.selectedTab = item.tab
					}
				}
			})

			ui.Spacer(c)

			// Subtle footer note
			ui.Column(c).Padding(0, 6).Gap(2).Children(func() {
				ui.Text(c, "常驻托盘守护中").FontSize(11).TextColor(colTextSubtle)
			})
		})
}

func (s *State) renderBanners(c *ui.Context) {
	if s.reminderBanner != "" {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(12).
			Padding(10, 20).
			Background(colWarningSoft).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colAccentBorder).
			Children(func() {
				ui.Text(c, s.reminderBanner).Bold().FontSize(13).TextColor(colAccent).Grow(1)
				if ui.Button(c.Key("dismiss-reminder"), "知道了").Clicked() {
					s.reminderBanner = ""
				}
			})
	}
	if s.errorBanner != "" {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(12).
			Padding(10, 20).
			Background(colDangerSoft).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colDanger.Alpha(0.45)).
			Children(func() {
				ui.Text(c, s.errorBanner).FontSize(13).TextColor(colDanger).Grow(1)
				if ui.Button(c.Key("dismiss-error"), "关闭").Clicked() {
					s.errorBanner = ""
				}
			})
	}
}

func (s *State) renderChatView(c *ui.Context, enqueue func(model.Command)) {
	// Clean top header — strictly NO SegmentID, ACPSessionID, or rotation markers (D8)
	ui.Row(c).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Padding(16, 24).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colBorder).
		Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "与 Dot 对话").Bold().FontSize(16).TextColor(colText)
				ui.Text(c, "连续对话流 · 一切如常，随时吩咐").FontSize(12).TextColor(colTextSubtle)
			})
			if s.status.Busy || s.streamingActive {
				ui.Row(c).
					AlignItems(ui.Center).
					Gap(8).
					Padding(5, 10).
					Radius(12).
					Background(colAccentSoft).
					Border(1, colAccentBorder).
					Children(func() {
						ui.Spinner(c).TextColor(colAccent)
						ui.Text(c, "Dot 正在处理").FontSize(12).TextColor(colAccent)
					})
			}
		})

	hasStreamRow := s.streamingActive || s.StreamingText != "" || s.StreamingThought != "" || s.ActiveToolTitle != "" || s.status.Busy
	totalRows := len(s.messages)
	if hasStreamRow {
		totalRows++
	}

	if totalRows == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(32).Gap(10).Children(func() {
			ui.Box(c).
				Size(48, 48).
				Radius(14).
				Background(colAccentSoft).
				Border(1, colAccentBorder).
				Center().
				Children(func() {
					ui.Text(c, "D").Bold().FontSize(22).TextColor(colAccent)
				})
			ui.Text(c, "你好，主人。我是 Dot。").Bold().FontSize(18).TextColor(colText)
			ui.Text(c, "有什么需要安排、记录或查证的，尽管告诉我。").FontSize(13).TextColor(colTextMuted)
		})
	} else {
		msgCount := len(s.messages)
		s.chatList.FollowEnd = true
		s.chatList.Key = func(i int) any {
			if i < msgCount {
				if s.messages[i].ID != "" {
					return s.messages[i].ID
				}
				return i
			}
			return "__streaming__"
		}

		ui.List(c, &s.chatList, totalRows, func(i int) {
			if i < msgCount {
				s.renderHistoryBubble(c, s.messages[i])
				return
			}
			s.renderStreamingBubble(c)
		}).Grow(1).FillWidth().Padding(20, 24).Gap(14)
	}

	// Bottom composer bar
	ui.Column(c).
		FillWidth().
		Padding(14, 24, 18, 24).
		BorderWidth(1, 0, 0, 0).
		BorderColor(colBorder).
		Background(colRail).
		Gap(8).
		Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.End).Children(func() {
				area := ui.TextArea(c.Key("chat-composer"), &s.chatInput).
					Placeholder("给 Dot 留言…（Enter 发送，Shift+Enter 换行）").
					Grow(1).
					MinHeight(46).
					MaxHeight(136).
					Padding(10, 12).
					Radius(10).
					Background(colSurface).
					Border(1, colBorderStrong).
					AutoFocus()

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

				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					if s.status.Busy || s.streamingActive {
						if ui.Button(c.Key("chat-cancel"), "停止").Padding(10, 14).Clicked() {
							enqueue(model.Command{Kind: model.CmdCancelTurn})
						}
					}
					trimmed := strings.TrimSpace(s.chatInput)
					sendBtn := ui.PrimaryButton(c.Key("chat-send"), "发送").
						Padding(10, 18).
						Disabled(trimmed == "")
					if sendBtn.Clicked() && trimmed != "" {
						s.chatInput = ""
						enqueue(model.Command{
							Kind: model.CmdSendMessage,
							Text: trimmed,
						})
					}
				})
			})
		})
}

func (s *State) renderHistoryBubble(c *ui.Context, msg model.HistoryMessage) {
	switch msg.Speaker {
	case model.SpeakerMaster:
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			ui.Column(c).MaxWidth(620).AlignItems(ui.End).Gap(4).Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					if ts := formatShortTime(msg.Timestamp); ts != "" {
						ui.Text(c, ts).FontSize(11).TextColor(colTextSubtle)
					}
					ui.Text(c, "主人").FontSize(11).Bold().TextColor(colTextMuted)
				})
				ui.Column(c).
					Padding(11, 15).
					Radius(12).
					Background(colMasterBubble).
					Border(1, colMasterBorder).
					Children(func() {
						markdown.View(c, msg.Text, &s.md)
					})
			})
		})

	case model.SpeakerSystem:
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
			ui.Text(c, msg.Text).
				FontSize(12).
				TextColor(colTextMuted).
				Padding(5, 12).
				Radius(12).
				Background(colSurfaceRecessed).
				Border(1, colBorder)
		})

	default:
		ui.Row(c).FillWidth().Justify(ui.Start).Children(func() {
			ui.Column(c).MaxWidth(680).AlignItems(ui.Start).Gap(4).Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Dot").
						FontSize(11).
						Bold().
						TextColor(colAccent).
						Padding(1, 7).
						Radius(6).
						Background(colAccentSoft)
					if ts := formatShortTime(msg.Timestamp); ts != "" {
						ui.Text(c, ts).FontSize(11).TextColor(colTextSubtle)
					}
				})
				ui.Column(c).
					Padding(12, 16).
					Radius(12).
					Background(colDotBubble).
					Border(1, colBorder).
					Children(func() {
						markdown.View(c, msg.Text, &s.md)
					})
			})
		})
	}
}

func (s *State) renderStreamingBubble(c *ui.Context) {
	ui.Row(c).FillWidth().Justify(ui.Start).Children(func() {
		ui.Column(c).MaxWidth(680).AlignItems(ui.Start).Gap(4).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "Dot").
					FontSize(11).
					Bold().
					TextColor(colAccent).
					Padding(1, 7).
					Radius(6).
					Background(colAccentSoft)
				ui.Spinner(c).TextColor(colAccent)
				ui.Text(c, "正在回复…").FontSize(11).TextColor(colTextMuted)
			})
			ui.Column(c).
				Padding(12, 16).
				Radius(12).
				Background(colDotBubble).
				Border(1, colAccentBorder).
				Gap(8).
				Children(func() {
					if s.ActiveToolTitle != "" {
						ui.Row(c).
							AlignItems(ui.Center).
							Gap(6).
							Padding(5, 10).
							Radius(8).
							Background(colSurfaceRecessed).
							Border(1, colBorder).
							Children(func() {
								ui.Spinner(c).TextColor(colAccent)
								ui.Text(c, "正在执行："+s.ActiveToolTitle).FontSize(12).TextColor(colTextMuted)
							})
					}
					if s.StreamingThought != "" {
						ui.Column(c).
							Padding(8, 10).
							Radius(6).
							Background(colSurfaceRecessed).
							BorderWidth(0, 0, 0, 2).
							BorderColor(colBorderStrong).
							Children(func() {
								ui.Text(c, "思考过程").FontSize(11).Bold().TextColor(colTextSubtle)
								ui.Text(c, s.StreamingThought).FontSize(12).TextColor(colTextMuted).Selectable()
							})
					}
					if s.StreamingText != "" {
						markdown.Stream(c, s.StreamingText, &s.md)
					} else if s.ActiveToolTitle == "" {
						ui.Text(c, "正在整理思路…").FontSize(13).TextColor(colTextMuted)
					}
				})
		})
	})
}

func (s *State) renderMemoryView(c *ui.Context, enqueue func(model.Command)) {
	ui.Row(c).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Padding(16, 24).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colBorder).
		Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "记忆档案").Bold().FontSize(16).TextColor(colText)
				ui.Text(c, "查看可溯源的长期约定与带版本历史的认知记录").FontSize(12).TextColor(colTextSubtle)
			})
		})

	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(20, 24).Gap(24).Children(func() {
			// Section 1: Agreements
			ui.Column(c).FillWidth().Gap(12).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, "约定（Agreements）").Bold().FontSize(15).TextColor(colText)
						ui.Text(c, fmt.Sprintf("%d 条生效", s.activeAgreementCountLocked())).
							FontSize(11).
							TextColor(colAccent).
							Padding(2, 8).
							Radius(10).
							Background(colAccentSoft)
					})
				})

				activeAgreements := s.activeAgreementsLocked()
				if len(activeAgreements) == 0 {
					renderEmptyCard(c, "暂无生效约定。对话中明确定下的规矩会附带原话出处保存在这里。")
				} else {
					for _, agr := range activeAgreements {
						a := agr
						ui.Column(c.Key("agr-" + a.ID)).
							FillWidth().
							Padding(14, 16).
							Radius(10).
							Background(colSurface).
							Border(1, colBorder).
							Gap(8).
							Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
										ui.Text(c, "出处: "+a.SourceMsgID).
											FontSize(11).
											Bold().
											TextColor(colAccent).
											Padding(3, 8).
											Radius(6).
											Background(colAccentSoft).
											Border(1, colAccentBorder)
										if !a.CreatedAt.IsZero() {
											ui.Text(c, formatLocalTime(a.CreatedAt)).FontSize(11).TextColor(colTextSubtle)
										}
									})
									if ui.Button(c.Key("del-agr-"+a.ID), "删除").Clicked() {
										enqueue(model.Command{
											Kind:     model.CmdRemoveAgreement,
											TargetID: a.ID,
										})
									}
								})

								ui.Text(c, a.Text).FontSize(14).TextColor(colText).Selectable()

								if strings.TrimSpace(a.SourceQuote) != "" {
									ui.Column(c).
										FillWidth().
										Padding(8, 12).
										Radius(6).
										Background(colSurfaceRecessed).
										BorderWidth(0, 0, 0, 3).
										BorderColor(colAccent).
										Gap(2).
										Children(func() {
											ui.Text(c, "主人原话").FontSize(11).TextColor(colTextSubtle)
											ui.Text(c, "“"+a.SourceQuote+"”").FontSize(12).TextColor(colTextMuted).Selectable()
										})
								}
							})
					}
				}
			})

			ui.Divider(c).Background(colBorder)

			// Section 2: Cognitions
			ui.Column(c).FillWidth().Gap(12).Children(func() {
				lastDream := "尚未做梦"
				if !s.dream.LastDreamAt.IsZero() {
					lastDream = "上次做梦：" + formatLocalTime(s.dream.LastDreamAt)
				}

				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Text(c, "认知（Cognitions）").Bold().FontSize(15).TextColor(colText)
						ui.Text(c, lastDream).FontSize(12).TextColor(colTextMuted)
					})
					if ui.PrimaryButton(c.Key("trigger-dream"), "立即做梦").Clicked() {
						enqueue(model.Command{Kind: model.CmdTriggerDream})
					}
				})

				if strings.TrimSpace(s.dream.PendingAgreementNotes) != "" {
					ui.Column(c).
						FillWidth().
						Padding(12, 14).
						Radius(8).
						Background(colAccentSoft).
						Border(1, colAccentBorder).
						Gap(4).
						Children(func() {
							ui.Text(c, "做梦反思待确认说明").Bold().FontSize(12).TextColor(colAccent)
							ui.Text(c, s.dream.PendingAgreementNotes).FontSize(13).TextColor(colText).Selectable()
						})
				}

				activeCognitions := s.activeCognitionsLocked()
				if len(activeCognitions) == 0 {
					renderEmptyCard(c, "暂无长期认知。Dot 会在日常交流与做梦整理后沉淀对你的理解。")
				} else {
					for _, cog := range activeCognitions {
						cg := cog
						expanded := s.expandedCognitionID == cg.ID

						ui.Column(c.Key("cog-" + cg.ID)).
							FillWidth().
							Padding(14, 16).
							Radius(10).
							Background(colSurface).
							Border(1, colBorder).
							Gap(10).
							Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
										ui.Text(c, fmt.Sprintf("v%d", cg.Version)).
											FontSize(11).
											Bold().
											TextColor(colAccent).
											Padding(2, 8).
											Radius(6).
											Background(colAccentSoft)
										if cg.Pinned {
											ui.Text(c, "已置顶").
												FontSize(11).
												Bold().
												TextColor(colSuccess).
												Padding(2, 8).
												Radius(6).
												Background(colSuccessSoft)
										}
										if !cg.UpdatedAt.IsZero() {
											ui.Text(c, formatLocalTime(cg.UpdatedAt)).FontSize(11).TextColor(colTextSubtle)
										}
									})

									ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
										histLabel := "展开版本历史"
										if expanded {
											histLabel = "收起版本历史"
										}
										if ui.Button(c.Key("hist-cog-"+cg.ID), histLabel).Clicked() {
											if expanded {
												s.expandedCognitionID = ""
											} else {
												s.expandedCognitionID = cg.ID
											}
										}

										pinLabel := "置顶"
										if cg.Pinned {
											pinLabel = "取消置顶"
										}
										if ui.Button(c.Key("pin-cog-"+cg.ID), pinLabel).Clicked() {
											nextPinned := !cg.Pinned
											enqueue(model.Command{
												Kind:     model.CmdPinCognition,
												TargetID: cg.ID,
												Pinned:   &nextPinned,
											})
										}

										if ui.Button(c.Key("del-cog-"+cg.ID), "删除").Clicked() {
											enqueue(model.Command{
												Kind:     model.CmdRemoveCognition,
												TargetID: cg.ID,
											})
										}
									})
								})

								ui.Text(c, cg.Text).FontSize(14).TextColor(colText).Selectable()

								if expanded {
									ui.Column(c).
										FillWidth().
										Padding(12, 14).
										Radius(8).
										Background(colSurfaceRecessed).
										Border(1, colBorder).
										Gap(8).
										Children(func() {
											ui.Text(c, fmt.Sprintf("版本演进记录（共 %d 个版本）", len(cg.History))).
												Bold().
												FontSize(12).
												TextColor(colAccent)
											if len(cg.History) == 0 {
												ui.Text(c, "暂无历史版本记录").FontSize(12).TextColor(colTextMuted)
											} else {
												for idx, ver := range cg.History {
													ui.Column(c.Key(fmt.Sprintf("ver-%s-%d", cg.ID, idx))).
														FillWidth().
														Padding(8, 10).
														Radius(6).
														Background(colSurface).
														Border(1, colBorder).
														Gap(4).
														Children(func() {
															ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
																ui.Text(c, fmt.Sprintf("v%d", ver.Version)).
																	Bold().
																	FontSize(11).
																	TextColor(colAccent)
																ui.Text(c, formatLocalTime(ver.UpdatedAt)).
																	FontSize(11).
																	TextColor(colTextSubtle)
																if ver.Source != "" {
																	ui.Text(c, "来源："+ver.Source).
																		FontSize(11).
																		TextColor(colTextMuted)
																}
															})
															ui.Text(c, ver.Text).FontSize(13).TextColor(colText).Selectable()
															if ver.Reason != "" {
																ui.Text(c, "原因："+ver.Reason).FontSize(12).TextColor(colTextMuted)
															}
														})
												}
											}
										})
								}
							})
					}
				}
			})
		})
	})
}

func (s *State) renderRemindersView(c *ui.Context, enqueue func(model.Command)) {
	ui.Row(c).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Padding(16, 24).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colBorder).
		Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "提醒与日程").Bold().FontSize(16).TextColor(colText)
				ui.Text(c, "由核心定时守护，关窗驻留托盘后依旧准时提醒").FontSize(12).TextColor(colTextSubtle)
			})
		})

	// Quick-add bar
	ui.Column(c).
		FillWidth().
		Padding(16, 24).
		Background(colRail).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colBorder).
		Gap(8).
		Children(func() {
			ui.Text(c, "新建提醒").Bold().FontSize(12).TextColor(colTextMuted)
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.TextInput(c.Key("reminder-when"), &s.reminderWhenInput).
					Placeholder("时间如 +30s / 2026-12-17 18:00").
					Width(240)
				textIn := ui.TextInput(c.Key("reminder-text"), &s.reminderTextInput).
					Placeholder("提醒内容").
					Grow(1)
				addClicked := ui.PrimaryButton(c.Key("reminder-add"), "添加").
					Disabled(strings.TrimSpace(s.reminderTextInput) == "" || strings.TrimSpace(s.reminderWhenInput) == "").
					Clicked()
				if addClicked || textIn.Submitted() {
					when := strings.TrimSpace(s.reminderWhenInput)
					body := strings.TrimSpace(s.reminderTextInput)
					if when != "" && body != "" {
						fireAt, cronExpr, err := parseReminderSchedule(when, s.now())
						if err != nil {
							s.errorBanner = err.Error()
						} else {
							s.errorBanner = ""
							s.reminderWhenInput = ""
							s.reminderTextInput = ""
							enqueue(model.Command{
								Kind:     model.CmdAddReminder,
								Text:     body,
								FireAt:   fireAt,
								CronExpr: cronExpr,
							})
						}
					}
				}
			})
		})

	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(20, 24).Gap(12).Children(func() {
			if len(s.reminders) == 0 {
				renderEmptyCard(c, "目前没有安排中的提醒。可以在上方快捷添加，或直接告诉 Dot。")
				return
			}
			for _, rem := range s.reminders {
				r := rem
				statusBg, statusFg := reminderStatusColors(r.Status)
				ui.Row(c.Key("rem-" + r.ID)).
					FillWidth().
					Padding(14, 16).
					Radius(10).
					Background(colSurface).
					Border(1, colBorder).
					AlignItems(ui.Center).
					Justify(ui.SpaceBetween).
					Gap(14).
					Children(func() {
						ui.Column(c).Grow(1).Gap(6).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, r.Status.NaturalZH()).
									FontSize(11).
									Bold().
									TextColor(statusFg).
									Padding(2, 8).
									Radius(6).
									Background(statusBg)
								if !r.FireAt.IsZero() {
									ui.Text(c, "触发时间："+formatLocalTime(r.FireAt)).
										FontSize(12).
										TextColor(colTextMuted)
								}
								if r.CronExpr != "" {
									ui.Text(c, "周期："+r.CronExpr).
										FontSize(12).
										TextColor(colTextSubtle)
								}
							})
							ui.Text(c, r.Text).FontSize(14).TextColor(colText).Selectable()
						})

						ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
							switch r.Status {
							case model.ReminderActive:
								if ui.Button(c.Key("pause-rem-"+r.ID), "暂停").Clicked() {
									enqueue(model.Command{
										Kind:     model.CmdPauseReminder,
										TargetID: r.ID,
									})
								}
							case model.ReminderPaused:
								if ui.Button(c.Key("resume-rem-"+r.ID), "恢复").Clicked() {
									enqueue(model.Command{
										Kind:     model.CmdResumeReminder,
										TargetID: r.ID,
									})
								}
							}
							if ui.Button(c.Key("del-rem-"+r.ID), "删除").Clicked() {
								enqueue(model.Command{
									Kind:     model.CmdDeleteReminder,
									TargetID: r.ID,
								})
							}
						})
					})
			}
		})
	})
}

func (s *State) renderSettingsView(c *ui.Context, enqueue func(model.Command)) {
	ui.Row(c).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Padding(16, 24).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colBorder).
		Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "设置与运行诊断").Bold().FontSize(16).TextColor(colText)
				ui.Text(c, "切换底层 ACP Agent、模型配置与查看技术运行态").FontSize(12).TextColor(colTextSubtle)
			})
		})

	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(20, 24).Gap(20).Children(func() {
			// Harness & Model config card
			ui.Column(c).
				FillWidth().
				Padding(18, 20).
				Radius(10).
				Background(colSurface).
				Border(1, colBorder).
				Gap(14).
				Children(func() {
					ui.Text(c, "Agent 与模型配置").Bold().FontSize(15).TextColor(colText)

					ui.Column(c).Gap(6).Children(func() {
						ui.Text(c, "Harness 引擎").FontSize(12).Bold().TextColor(colTextMuted)
						ui.Segmented(c.Key("settings-harness"), &s.harnessIdx, "claude", "codex", "opencode", "custom").
							Label("Harness 引擎")
					})

					ui.Column(c).Gap(6).Children(func() {
						ui.Text(c, "模型名称（Model）").FontSize(12).Bold().TextColor(colTextMuted)
						ui.TextInput(c.Key("settings-model"), &s.modelInput).
							Placeholder("留空使用引擎默认模型").
							FillWidth()
					})

					ui.Column(c).Gap(6).Children(func() {
						ui.Text(c, "思考力度（Effort）").FontSize(12).Bold().TextColor(colTextMuted)
						ui.Segmented(c.Key("settings-effort"), &s.effortIdx, "low", "medium", "high").
							Label("思考力度")
					})

					ui.Column(c).Gap(6).Children(func() {
						ui.Text(c, "Magpie 网关地址（可选）").FontSize(12).Bold().TextColor(colTextMuted)
						ui.TextInput(c.Key("settings-magpie"), &s.magpieURLInput).
							Placeholder("例如 https://magpie.example.com").
							FillWidth()
					})

					ui.Row(c).AlignItems(ui.Center).Gap(10).Margin(4, 0, 0, 0).Children(func() {
						if ui.PrimaryButton(c.Key("settings-save-harness"), "保存并切换 Agent").Clicked() {
							hc := s.config.Harness
							if s.harnessIdx >= 0 && s.harnessIdx < len(harnessOptions) {
								hc.Kind = harnessOptions[s.harnessIdx]
							}
							hc.Model = strings.TrimSpace(s.modelInput)
							if s.effortIdx >= 0 && s.effortIdx < len(effortOptions) {
								hc.Effort = effortOptions[s.effortIdx]
							}
							hc.MagpieURL = strings.TrimSpace(s.magpieURLInput)
							s.settingsSaved = fmt.Sprintf("已请求切换至 %s", hc.Kind)
							enqueue(model.Command{
								Kind:    model.CmdSwitchHarness,
								Harness: &hc,
							})
						}

						if ui.Button(c.Key("settings-rotate-segment"), "手动换段").Clicked() {
							enqueue(model.Command{
								Kind:   model.CmdRotateSegment,
								Reason: "manual_ui",
							})
						}

						if s.settingsSaved != "" {
							ui.Text(c, s.settingsSaved).FontSize(12).TextColor(colAccent)
						}
					})
				})

			// Read-only Runtime Diagnostics card (technical IDs live ONLY here per D8)
			ui.Column(c).
				FillWidth().
				Padding(18, 20).
				Radius(10).
				Background(colSurface).
				Border(1, colBorder).
				Gap(12).
				Children(func() {
					ui.Text(c, "运行诊断").Bold().FontSize(15).TextColor(colText)

					activeHarness := string(s.status.Harness)
					if activeHarness == "" {
						activeHarness = string(s.config.Harness.Kind)
					}
					activeModel := s.status.Model
					if activeModel == "" {
						activeModel = s.config.Harness.Model
					}
					if activeModel == "" {
						activeModel = "（默认）"
					}
					segID := s.status.SegmentID
					if segID == "" {
						segID = s.segment.SegmentID
					}
					if segID == "" {
						segID = "—"
					}
					sessionID := s.status.ACPSessionID
					if sessionID == "" {
						sessionID = s.segment.ACPSessionID
					}
					if sessionID == "" {
						sessionID = "—"
					}
					ipcAddr := s.status.IPCAddr
					if ipcAddr == "" {
						ipcAddr = "—"
					}
					browserState := "未连接"
					if s.status.BrowserConnected {
						browserState = "已连接"
					}

					renderDiagRow(c, "当前引擎", activeHarness)
					renderDiagRow(c, "当前模型", activeModel)
					renderDiagRow(c, "会话段编号", segID)
					renderDiagRow(c, "ACP 会话 ID", sessionID)
					renderDiagRow(c, "本地 IPC 地址", ipcAddr)
					renderDiagRow(c, "托管浏览器", browserState)
					renderDiagRow(c, "段内轮次 / 估算 Token", fmt.Sprintf("%d 轮 / %d tokens", s.status.TurnCount, s.status.EstimatedTokens))
				})
		})
	})
}

func renderDiagRow(c *ui.Context, label, value string) {
	ui.Row(c).
		FillWidth().
		Padding(8, 12).
		Radius(6).
		Background(colSurfaceRecessed).
		Border(1, colBorder).
		Justify(ui.SpaceBetween).
		AlignItems(ui.Center).
		Gap(12).
		Children(func() {
			ui.Text(c, label).FontSize(12).TextColor(colTextMuted)
			ui.Text(c, value).FontSize(12).Bold().TextColor(colText).Selectable()
		})
}

func renderEmptyCard(c *ui.Context, text string) {
	ui.Column(c).
		FillWidth().
		Padding(20, 18).
		Radius(10).
		Background(colSurfaceRecessed).
		Border(1, colBorder).
		Children(func() {
			ui.Text(c, text).FontSize(13).TextColor(colTextMuted)
		})
}

func reminderStatusColors(status model.ReminderStatus) (bg, fg ui.Color) {
	switch status {
	case model.ReminderActive:
		return colSuccessSoft, colSuccess
	case model.ReminderPaused:
		return colWarningSoft, colWarning
	case model.ReminderFired:
		return colAccentSoft, colAccent
	case model.ReminderCancelled:
		return colDangerSoft, colDanger
	default:
		return colSurfaceRecessed, colTextMuted
	}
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

func (s *State) activeAgreementCountLocked() int {
	n := 0
	for _, a := range s.agreements {
		if a.Active {
			n++
		}
	}
	return n
}

func (s *State) activeCognitionsLocked() []model.Cognition {
	var out []model.Cognition
	for _, cg := range s.cognitions {
		if cg.Active {
			out = append(out, cg)
		}
	}
	return out
}

func (s *State) activeCognitionCountLocked() int {
	n := 0
	for _, cg := range s.cognitions {
		if cg.Active {
			n++
		}
	}
	return n
}

func (s *State) activeReminderCountLocked() int {
	n := 0
	for _, r := range s.reminders {
		if r.Status == model.ReminderActive || r.Status == model.ReminderPaused {
			n++
		}
	}
	return n
}

func countBadge(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("%d", n)
}
