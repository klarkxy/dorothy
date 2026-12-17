package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

func (s *State) buildDisplayRowsLocked() []chatDisplayRow {
	now := s.now()
	hasStream := s.streamingActive || s.StreamingText != "" || s.StreamingThought != "" || s.ActiveToolTitle != "" || s.status.Busy
	if len(s.messages) == 0 && !hasStream {
		return nil
	}

	rows := make([]chatDisplayRow, 0, len(s.messages)+4)
	var lastDay time.Time
	hasLastDay := false
	for i, msg := range s.messages {
		if !msg.Timestamp.IsZero() && (!hasLastDay || !sameLocalDay(lastDay, msg.Timestamp)) {
			label := formatDateDivider(msg.Timestamp, now)
			if label != "" {
				rows = append(rows, chatDisplayRow{
					kind:      chatRowDate,
					key:       "date-" + msg.Timestamp.Local().Format("2006-01-02"),
					dateLabel: label,
				})
				lastDay = msg.Timestamp
				hasLastDay = true
			}
		}
		key := msg.ID
		if key == "" {
			key = fmt.Sprintf("msg-%d", i)
		}
		rows = append(rows, chatDisplayRow{
			kind: chatRowMessage,
			key:  key,
			msg:  msg,
		})
	}

	if hasStream {
		rows = append(rows, chatDisplayRow{
			kind: chatRowStreaming,
			key:  "__streaming__",
		})
	}
	return rows
}

func (s *State) renderActiveOverlay(c *ui.Context, colors palette, enqueue func(model.Command)) {
	if s.activeOverlay == OverlayNone || s.activeOverlay == "" {
		return
	}

	open := true
	winW, winH := c.Size()
	sheetW := min(float32(432), max(float32(300), winW-28))
	maxSheetH := max(float32(360), winH-84)
	sheetH := min(float32(660), maxSheetH)

	ui.DialogBase(c.Key("overlay-sheet"), &open, func(backdrop, panel ui.Element) {
		applySheetChrome(backdrop, panel, colors)
		if s.activeOverlay == OverlaySettings {
			panel.Width(sheetW).MaxHeight(maxSheetH)
		} else {
			panel.Width(sheetW).Height(sheetH)
		}

		switch s.activeOverlay {
		case OverlayAgentPicker:
			s.renderAgentPickerSheet(c, colors, enqueue)
		case OverlayMemory:
			s.renderMemorySheet(c, colors, enqueue)
		case OverlayReminders:
			s.renderRemindersSheet(c, colors, enqueue)
		case OverlaySettings:
			s.renderSettingsSheet(c, maxSheetH-46, colors, enqueue)
		}
	})

	if !open {
		s.activeOverlay = OverlayNone
	}
}

func (s *State) renderSheetHeader(c *ui.Context, title string, colors palette, rightAction func()) {
	ui.Row(c).
		FillWidth().
		Height(46).
		Padding(0, 12, 0, 16).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Border).
		AlignItems(ui.Center).
		Gap(8).
		Shrink(0).
		Children(func() {
			ui.Text(c, title).FontSize(14).Bold().TextColor(colors.Text).NoWrap()
			ui.Spacer(c)
			if rightAction != nil {
				rightAction()
			}
			if uiCloseIconButton(c, "sheet-close", colors).Clicked() {
				s.activeOverlay = OverlayNone
			}
		})
}

// --- 1. Agent & Model Picker Sheet ---

func (s *State) renderAgentPickerSheet(c *ui.Context, colors palette, enqueue func(model.Command)) {
	installed := s.installedAgentsLocked()
	uninstalled := s.uninstalledAgentsLocked()
	activeID := s.activeAgentIDLocked()

	if s.pickerAgentID == "" {
		s.pickerAgentID = activeID
	}
	selectedAgent, hasSelected := s.findAgentLocked(s.pickerAgentID)
	if !hasSelected && len(installed) > 0 {
		selectedAgent = installed[0]
		s.pickerAgentID = selectedAgent.ID
		hasSelected = true
	}

	ui.Column(c).Fill().Children(func() {
		s.renderSheetHeader(c, "Agent 与模型", colors, func() {
			lbl := "+ 自定义"
			if s.pickerShowAddCustom {
				lbl = "取消添加"
			}
			if uiQuietAction(c, "toggle-add-custom", lbl, colors, false).Clicked() {
				s.pickerShowAddCustom = !s.pickerShowAddCustom
				s.customFormError = ""
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 18, 16).Gap(14).Children(func() {
				// Inline custom ACP form appears at the top when toggled open
				if s.pickerShowAddCustom {
					ui.Column(c).
						FillWidth().
						Padding(12, 14).
						Radius(10).
						Background(colors.SurfaceSoft).
						Gap(8).
						Children(func() {
							ui.Text(c, "添加自定义 ACP").FontSize(12.5).Bold().TextColor(colors.Text)
							uiFieldRow(c, "custom-name", "名称", &s.customNameInput, "例如 My Agent", colors)
							uiFieldRow(c, "custom-cmd", "命令", &s.customCmdInput, "例如 my-agent", colors)
							uiFieldRow(c, "custom-args", "参数（空格分隔）", &s.customArgsInput, "例如 acp --stdio", colors)

							if s.customFormError != "" {
								ui.Text(c, s.customFormError).FontSize(11.5).TextColor(colors.Danger)
							}

							ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
								if uiCompactButton(c, "submit-custom-agent", "添加", colors, true, false).Clicked() {
									name := strings.TrimSpace(s.customNameInput)
									cmdStr := strings.TrimSpace(s.customCmdInput)
									if cmdStr == "" {
										s.customFormError = "请填写命令路径或可执行文件名"
									} else {
										if name == "" {
											name = cmdStr
										}
										ca := model.CustomAgentConfig{
											ID:      slugifyAgentID(name, cmdStr),
											Name:    name,
											Command: cmdStr,
											Args:    strings.Fields(strings.TrimSpace(s.customArgsInput)),
										}
										s.customNameInput = ""
										s.customCmdInput = ""
										s.customArgsInput = ""
										s.customFormError = ""
										s.pickerShowAddCustom = false
										enqueue(model.Command{
											Kind:        model.CmdAddCustomAgent,
											CustomAgent: &ca,
										})
									}
								}
							})
						})
				}

				// Section 1: Installed local ACP agents
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
						ui.Text(c, "本机可用").FontSize(12).Bold().TextColor(colors.TextMuted)
						ui.Text(c, fmt.Sprintf("%d 个", len(installed))).FontSize(11.5).TextColor(colors.TextDim)
					})

					if len(installed) == 0 {
						ui.Box(c).
							FillWidth().
							Padding(12, 14).
							Radius(10).
							Background(colors.SurfaceSoft).
							Children(func() {
								ui.Text(c, "未检测到已安装的 ACP CLI，可在下方添加自定义命令。").
									FontSize(12.5).
									TextColor(colors.TextMuted)
							})
					} else {
						ui.Column(c).FillWidth().Gap(4).Children(func() {
							for _, ag := range installed {
								agent := ag
								isFocused := strings.EqualFold(s.pickerAgentID, agent.ID)
								isActive := strings.EqualFold(activeID, agent.ID)

								row := ui.ButtonBase(c.Key("pick-agent-" + agent.ID)).
									FillWidth().
									Padding(9, 12).
									Radius(10).
									AlignItems(ui.Center).
									Justify(ui.SpaceBetween).
									Gap(8).
									Cursor(ui.CursorPointer).
									Transition(uiColorTransition)

								rowBg := colors.Canvas
								rowBorder := colors.Border
								if isFocused {
									rowBg = colors.AccentSoft
									rowBorder = colors.Accent.Alpha(0.55)
								} else if row.Hovered() {
									rowBg = colors.SurfaceHover
								}
								row.Background(rowBg).Border(1, rowBorder)

								row.Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(8).Grow(1).MinWidth(0).Children(func() {
										dotCol := colors.BorderFocus
										if isActive {
											dotCol = colors.Success
										} else if isFocused {
											dotCol = colors.Accent
										}
										ui.Box(c).Size(6, 6).Radius(3).Background(dotCol).Shrink(0)
										nameTxt := ui.Text(c, agent.Name).FontSize(13).TextColor(colors.Text).MaxLines(1).Ellipsis("…")
										if isFocused || isActive {
											nameTxt.Bold()
										}
										if agent.Custom {
											ui.Text(c, "自定义").
												FontSize(10.5).
												TextColor(colors.TextMuted).
												Padding(1, 5).
												Radius(4).
												Background(colors.SurfaceSoft).
												NoWrap()
										}
									})

									ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
										if isActive {
											ui.Text(c, "当前").FontSize(11.5).TextColor(colors.Accent).NoWrap()
										}
										if agent.Custom {
											if uiQuietAction(c, "rm-custom-"+agent.ID, "移除", colors, true).Clicked() {
												enqueue(model.Command{
													Kind:     model.CmdRemoveCustomAgent,
													TargetID: agent.ID,
												})
											}
										}
									})
								})

								if row.Clicked() {
									s.pickerAgentID = agent.ID
									if strings.EqualFold(activeID, agent.ID) {
										s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
									} else {
										s.pickerEffortDraft = strings.TrimSpace(agent.CurrentEffort)
									}
									s.triggerLazyProbeLocked(agent.ID, enqueue)
								}
							}
						})
					}
				})

				// Section 2: Models & Effort for selected installed agent
				if hasSelected && selectedAgent.Installed {
					s.renderSelectedAgentModels(c, selectedAgent, activeID, colors, enqueue)
				}

				// Section 3: Collapsible uninstalled ACP agents
				if len(uninstalled) > 0 {
					ui.Column(c).FillWidth().Gap(6).Children(func() {
						disc := ui.ButtonBase(c.Key("toggle-uninstalled")).
							FillWidth().
							Padding(6, 6).
							Gap(6).
							Justify(ui.Start).
							AlignItems(ui.Center).
							Cursor(ui.CursorPointer).
							Radius(6)
						if disc.Hovered() {
							disc.Background(colors.SurfaceHover)
						}
						disc.Children(func() {
							deg := float32(0)
							if s.pickerShowUninstalled {
								deg = 90
							}
							uiChevron(c, deg, colors.TextDim)
							ui.Text(c, fmt.Sprintf("更多未安装的 ACP (%d)", len(uninstalled))).
								FontSize(12).
								TextColor(colors.TextDim).
								NoWrap()
						})
						if disc.Clicked() {
							s.pickerShowUninstalled = !s.pickerShowUninstalled
						}

						if s.pickerShowUninstalled {
							ui.Column(c).FillWidth().Gap(4).Padding(2, 0, 0, 4).Children(func() {
								for _, ag := range uninstalled {
									cmdHint := strings.TrimSpace(ag.Command)
									if len(ag.Args) > 0 {
										cmdHint += " " + strings.Join(ag.Args, " ")
									}
									ui.Row(c.Key("uninst-" + ag.ID)).
										FillWidth().
										Padding(6, 10).
										Radius(8).
										Background(colors.Canvas).
										AlignItems(ui.Center).
										Justify(ui.SpaceBetween).
										Gap(8).
										Children(func() {
											ui.Text(c, ag.Name).FontSize(12.5).TextColor(colors.TextMuted).NoWrap()
											ui.Text(c, cmdHint).FontSize(11.5).TextColor(colors.TextDim).MaxLines(1).Ellipsis("…")
										})
								}
							})
						}
					})
				}

			})
		})
	})
}

func (s *State) renderSelectedAgentModels(c *ui.Context, agent model.DiscoveredAgent, activeID string, colors palette, enqueue func(model.Command)) {
	isCurrentAgent := strings.EqualFold(activeID, agent.ID)
	currentModel := ""
	if isCurrentAgent {
		currentModel = strings.TrimSpace(s.config.Harness.Model)
	}
	if currentModel == "" {
		currentModel = defaultModelID
	}

	models := normalizedAgentModels(agent)
	if isCurrentAgent && currentModel != "" && !strings.EqualFold(currentModel, defaultModelID) {
		found := false
		for _, opt := range models {
			if strings.EqualFold(opt.ID, currentModel) {
				found = true
				break
			}
		}
		if !found {
			models = append(models, model.ModelOption{
				ID:   currentModel,
				Name: compactModelName(currentModel),
			})
		}
	}
	efforts := effortsForAgentModel(agent, currentModel)
	currentEffort := strings.TrimSpace(s.pickerEffortDraft)
	if currentEffort == "" && isCurrentAgent {
		currentEffort = strings.TrimSpace(s.config.Harness.Effort)
	}
	if currentEffort == "" {
		currentEffort = strings.TrimSpace(agent.CurrentEffort)
	}

	ui.Column(c).
		FillWidth().
		Padding(12, 14).
		Radius(12).
		Background(colors.SurfaceSoft).
		Gap(10).
		Children(func() {
			// Header row
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Text(c, agent.Name+" · 模型").FontSize(12.5).Bold().TextColor(colors.Text).NoWrap()
				if agent.Probing {
					ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
						uiPulseDot(c, colors.Accent, 5, true)
						ui.Text(c, "正在获取模型…").FontSize(11.5).TextColor(colors.TextMuted).NoWrap()
					})
				} else {
					actionLabel := "获取模型"
					if agent.Probed || agent.ProbeError != "" {
						actionLabel = "刷新"
					}
					if uiQuietAction(c, "probe-agent-"+agent.ID, actionLabel, colors, false).Clicked() {
						if s.probedOnOpen != nil {
							delete(s.probedOnOpen, strings.ToLower(agent.ID))
						}
						enqueue(model.Command{
							Kind:     model.CmdProbeAgent,
							TargetID: agent.ID,
						})
					}
				}
			})

			if agent.ProbeError != "" {
				ui.Text(c, "暂未获取到模型列表，可直接用 CLI 默认启动。").
					FontSize(11.5).
					TextColor(colors.TextMuted)
			}

			// Model list
			ui.Column(c).FillWidth().Gap(4).Children(func() {
				for _, opt := range models {
					m := opt
					selected := isCurrentAgent && (strings.EqualFold(currentModel, m.ID) || (m.ID == defaultModelID && strings.TrimSpace(s.config.Harness.Model) == ""))

					btn := ui.ButtonBase(c.Key("pick-model-" + agent.ID + "-" + m.ID)).
						FillWidth().
						Padding(7, 10).
						Radius(8).
						AlignItems(ui.Center).
						Justify(ui.SpaceBetween).
						Gap(8).
						Cursor(ui.CursorPointer).
						Transition(uiColorTransition)

					bg := colors.Surface
					border := colors.Border
					if selected {
						bg = colors.AccentSoft
						border = colors.Accent
					} else if btn.Hovered() {
						bg = colors.SurfaceHover
					}
					btn.Background(bg).Border(1, border)

					btn.Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
							lbl := ui.Text(c, m.Name).FontSize(12.5).TextColor(colors.Text).MaxLines(1).Ellipsis("…")
							if selected {
								lbl.Bold().TextColor(colors.Accent)
							}
							if m.ID != defaultModelID && !strings.EqualFold(m.Name, m.ID) {
								ui.Text(c, m.ID).FontSize(11).TextColor(colors.TextDim).MaxLines(1).Ellipsis("…")
							}
						})
						if selected {
							ui.Text(c, "已选").FontSize(11).TextColor(colors.Accent).NoWrap()
						}
					})

					if btn.Clicked() {
						next := s.config.Harness
						next.Kind = model.HarnessKind(agent.ID)
						if m.ID == defaultModelID {
							next.Model = ""
						} else {
							next.Model = m.ID
						}
						if currentEffort != "" {
							next.Effort = currentEffort
						}
						s.activeOverlay = OverlayNone
						enqueue(model.Command{
							Kind:    model.CmdSwitchHarness,
							Harness: &next,
						})
					}
				}
			})

			// Canonical weak-to-strong reasoning effort pills (only when advertised)
			if len(efforts) > 0 {
				ui.Column(c).FillWidth().Gap(6).Padding(4, 0, 0, 0).Children(func() {
					ui.Text(c, "思考强度").FontSize(11.5).TextColor(colors.TextMuted)
					ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
						for _, ef := range efforts {
							eff := ef
							selected := strings.EqualFold(currentEffort, eff)
							if uiChoicePill(c, "pick-effort-"+agent.ID+"-"+eff, effortLabelZH(eff), selected, colors).Clicked() {
								s.pickerEffortDraft = eff
								next := s.config.Harness
								next.Kind = model.HarnessKind(agent.ID)
								if !isCurrentAgent {
									next.Model = ""
								}
								next.Effort = eff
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

// --- 2. Memory Sheet (约定 | 认知) ---

func (s *State) renderMemorySheet(c *ui.Context, colors palette, enqueue func(model.Command)) {
	agreements := s.activeAgreementsLocked()
	cognitions := s.activeCognitionsLocked()

	agrLabel := "约定"
	if len(agreements) > 0 {
		agrLabel = fmt.Sprintf("约定 %d", len(agreements))
	}
	cogLabel := "认知"
	if len(cognitions) > 0 {
		cogLabel = fmt.Sprintf("认知 %d", len(cognitions))
	}

	ui.Column(c).Fill().Children(func() {
		s.renderSheetHeader(c, "记忆", colors, func() {
			if uiQuietAction(c, "trigger-dream", "整理记忆", colors, false).Clicked() {
				enqueue(model.Command{Kind: model.CmdTriggerDream})
			}
		})

		ui.Box(c).FillWidth().Padding(12, 16, 4, 16).Shrink(0).Children(func() {
			uiSegmentedControl(c, "memory-subtabs", &s.memorySubTab, []string{agrLabel, cogLabel}, colors)
		})

		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(12, 16, 18, 16).Gap(10).Children(func() {
				if s.memorySubTab == 0 {
					s.renderAgreementsList(c, agreements, colors, enqueue)
				} else {
					s.renderCognitionsList(c, cognitions, colors, enqueue)
				}
			})
		})
	})
}

func (s *State) renderAgreementsList(c *ui.Context, agreements []model.Agreement, colors palette, enqueue func(model.Command)) {
	if len(agreements) == 0 {
		ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
			ui.Text(c, "还没有约定，对话中定下的规矩会记在这里。").FontSize(12.5).TextColor(colors.TextDim)
		})
		return
	}

	for _, agr := range agreements {
		a := agr
		ui.Column(c.Key("agr-" + a.ID)).
			FillWidth().
			Padding(12, 14).
			Radius(10).
			Background(colors.Canvas).
			Border(1, colors.Border).
			Gap(6).
			Children(func() {
				ui.Text(c, a.Text).FontSize(13.5).LineHeight(1.48).TextColor(colors.Text).Selectable()

				quote := strings.TrimSpace(a.SourceQuote)
				if quote != "" {
					ui.Text(c, "原话：“"+quote+"”").
						FontSize(12).
						LineHeight(1.45).
						TextColor(colors.TextMuted).
						Selectable()
				}

				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					meta := formatLocalTime(a.CreatedAt)
					if quote == "" && a.SourceMsgID != "" {
						meta = a.SourceMsgID
					}
					metaEl := ui.Text(c, meta).FontSize(11.5).TextColor(colors.TextDim)
					if a.SourceMsgID != "" {
						metaEl.Tooltip(a.SourceMsgID)
					}
					if uiQuietAction(c, "del-agr-"+a.ID, "删除", colors, true).Clicked() {
						enqueue(model.Command{
							Kind:     model.CmdRemoveAgreement,
							TargetID: a.ID,
						})
					}
				})
			})
	}
}

func (s *State) renderCognitionsList(c *ui.Context, cognitions []model.Cognition, colors palette, enqueue func(model.Command)) {
	if !s.dream.LastDreamAt.IsZero() {
		ui.Text(c, "上次整理："+formatLocalTime(s.dream.LastDreamAt)).
			FontSize(11.5).
			TextColor(colors.TextDim)
	}

	if strings.TrimSpace(s.dream.PendingAgreementNotes) != "" {
		ui.Column(c).
			FillWidth().
			Padding(10, 12).
			Radius(10).
			Background(colors.AccentSoft).
			Gap(3).
			Children(func() {
				ui.Text(c, "整理备注").FontSize(11.5).Bold().TextColor(colors.Accent)
				ui.Text(c, s.dream.PendingAgreementNotes).FontSize(12.5).TextColor(colors.Text).Selectable()
			})
	}

	if len(cognitions) == 0 {
		ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
			ui.Text(c, "还没有长期认知，日常交流中会慢慢沉淀。").FontSize(12.5).TextColor(colors.TextDim)
		})
		return
	}

	for _, cog := range cognitions {
		cg := cog
		expanded := s.expandedCognitionID == cg.ID

		ui.Column(c.Key("cog-" + cg.ID)).
			FillWidth().
			Padding(12, 14).
			Radius(10).
			Background(colors.Canvas).
			Border(1, colors.Border).
			Gap(8).
			Children(func() {
				// Clickable cognition body to toggle version history
				bodyBtn := ui.ButtonBase(c.Key("cog-body-" + cg.ID)).
					FillWidth().
					Justify(ui.Start).
					AlignItems(ui.Start).
					Cursor(ui.CursorPointer).
					Children(func() {
						ui.Text(c, cg.Text).FontSize(13.5).LineHeight(1.48).TextColor(colors.Text)
					})
				if bodyBtn.Clicked() {
					if expanded {
						s.expandedCognitionID = ""
					} else {
						s.expandedCognitionID = cg.ID
					}
				}

				// Compact meta & quiet actions row
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, fmt.Sprintf("v%d", cg.Version)).
							FontSize(11).
							TextColor(colors.TextMuted).
							Padding(1.5, 6).
							Radius(5).
							Background(colors.SurfaceSoft).
							NoWrap()
						if cg.Pinned {
							ui.Text(c, "已置顶").
								FontSize(11).
								TextColor(colors.Accent).
								Padding(1.5, 6).
								Radius(5).
								Background(colors.AccentSoft).
								NoWrap()
						}
						if !cg.UpdatedAt.IsZero() {
							ui.Text(c, formatLocalTime(cg.UpdatedAt)).FontSize(11.5).TextColor(colors.TextDim).NoWrap()
						}
					})

					ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
						histLabel := "历史"
						if expanded {
							histLabel = "收起"
						}
						if uiQuietAction(c, "hist-cog-"+cg.ID, histLabel, colors, false).Clicked() {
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
						if uiQuietAction(c, "pin-cog-"+cg.ID, pinLabel, colors, false).Clicked() {
							nextPinned := !cg.Pinned
							enqueue(model.Command{
								Kind:     model.CmdPinCognition,
								TargetID: cg.ID,
								Pinned:   &nextPinned,
							})
						}

						if uiQuietAction(c, "del-cog-"+cg.ID, "删除", colors, true).Clicked() {
							enqueue(model.Command{
								Kind:     model.CmdRemoveCognition,
								TargetID: cg.ID,
							})
						}
					})
				})

				// Expanded version history (v1 -> v2 with date & reason)
				if expanded {
					ui.Column(c).
						FillWidth().
						Padding(10, 12).
						Radius(8).
						Background(colors.SurfaceSoft).
						Gap(8).
						Children(func() {
							if len(cg.History) == 0 {
								ui.Text(c, "暂无更早版本").FontSize(12).TextColor(colors.TextDim)
							} else {
								for idx, ver := range cg.History {
									ui.Column(c.Key(fmt.Sprintf("ver-%s-%d", cg.ID, idx))).
										FillWidth().
										Gap(3).
										Children(func() {
											if idx > 0 {
												ui.Divider(c).Background(colors.Border)
											}
											ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
												ui.Text(c, fmt.Sprintf("v%d", ver.Version)).FontSize(11).Bold().TextColor(colors.Accent)
												if !ver.UpdatedAt.IsZero() {
													ui.Text(c, formatLocalTime(ver.UpdatedAt)).FontSize(11).TextColor(colors.TextDim)
												}
											})
											ui.Text(c, ver.Text).FontSize(12.5).LineHeight(1.45).TextColor(colors.Text).Selectable()
											if strings.TrimSpace(ver.Reason) != "" {
												ui.Text(c, ver.Reason).FontSize(11.5).TextColor(colors.TextMuted)
											}
										})
								}
							}
						})
				}
			})
	}
}

// --- 3. Reminders Sheet ---

func (s *State) renderRemindersSheet(c *ui.Context, colors palette, enqueue func(model.Command)) {
	now := s.now()

	ui.Column(c).Fill().Children(func() {
		s.renderSheetHeader(c, "提醒", colors, nil)

		// Compact inline quick-add section
		ui.Column(c).
			FillWidth().
			Padding(12, 16).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Border).
			Gap(8).
			Shrink(0).
			Children(func() {
				// Quick presets
				ui.Row(c).AlignItems(ui.Center).Gap(6).Wrap().Children(func() {
					for _, preset := range []string{"+30m", "明天 09:00"} {
						p := preset
						if uiChoicePill(c, "rem-preset-"+p, p, strings.TrimSpace(s.reminderWhenInput) == p, colors).Clicked() {
							s.reminderWhenInput = p
							s.reminderFormError = ""
						}
					}
				})

				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Row(c).
						Width(118).
						PaddingX(9).
						PaddingY(6).
						Background(colors.Canvas).
						Border(1, colors.Border).
						Radius(8).
						Shrink(0).
						Children(func() {
							ui.TextInputBase(c.Key("rem-when"), &s.reminderWhenInput).
								Grow(1).
								Placeholder("+30m").
								FontSize(12.5).
								TextColor(colors.Text)
						})
					ui.Row(c).
						Grow(1).
						PaddingX(9).
						PaddingY(6).
						Background(colors.Canvas).
						Border(1, colors.Border).
						Radius(8).
						Children(func() {
							ui.TextInputBase(c.Key("rem-text"), &s.reminderTextInput).
								Grow(1).
								Placeholder("提醒内容…").
								FontSize(12.5).
								TextColor(colors.Text)
						})
					if uiCompactButton(c, "rem-add", "添加", colors, true, false).Clicked() {
						text := strings.TrimSpace(s.reminderTextInput)
						when := strings.TrimSpace(s.reminderWhenInput)
						if text == "" {
							s.reminderFormError = "请输入提醒内容"
						} else {
							fireAt, cronExpr, err := parseReminderSchedule(when, now)
							if err != nil {
								s.reminderFormError = err.Error()
							} else {
								s.reminderWhenInput = ""
								s.reminderTextInput = ""
								s.reminderFormError = ""
								enqueue(model.Command{
									Kind:     model.CmdAddReminder,
									Text:     text,
									FireAt:   fireAt,
									CronExpr: cronExpr,
								})
							}
						}
					}
				})

				if s.reminderFormError != "" {
					ui.Text(c, s.reminderFormError).FontSize(11.5).TextColor(colors.Danger)
				}
			})

		// Reminder list
		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(12, 16, 18, 16).Gap(8).Children(func() {
				if len(s.reminders) == 0 {
					ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
						ui.Text(c, "暂无提醒").FontSize(12.5).TextColor(colors.TextDim)
					})
					return
				}

				for _, item := range s.reminders {
					rem := item
					dotCol := colors.TextDim
					switch rem.Status {
					case model.ReminderActive:
						dotCol = colors.Success
					case model.ReminderPaused:
						dotCol = colors.Warning
					case model.ReminderFired:
						dotCol = colors.Accent
					}

					sched := formatHumanTime(rem.FireAt, now)
					if rem.CronExpr != "" {
						sched = "周期 " + rem.CronExpr
					}

					ui.Column(c.Key("rem-" + rem.ID)).
						FillWidth().
						Padding(11, 14).
						Radius(10).
						Background(colors.Canvas).
						Border(1, colors.Border).
						Gap(6).
						Children(func() {
							ui.Text(c, rem.Text).FontSize(13.5).LineHeight(1.45).TextColor(colors.Text).Selectable()

							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
								ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
									ui.Box(c).Size(6, 6).Radius(3).Background(dotCol).Shrink(0)
									ui.Text(c, rem.Status.NaturalZH()).FontSize(11.5).TextColor(colors.TextMuted).NoWrap()
									ui.Text(c, "·").FontSize(11.5).TextColor(colors.TextDim)
									ui.Text(c, sched).FontSize(11.5).TextColor(colors.TextDim).NoWrap()
								})

								ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
									switch rem.Status {
									case model.ReminderActive:
										if uiQuietAction(c, "pause-rem-"+rem.ID, "暂停", colors, false).Clicked() {
											enqueue(model.Command{Kind: model.CmdPauseReminder, TargetID: rem.ID})
										}
									case model.ReminderPaused:
										if uiQuietAction(c, "resume-rem-"+rem.ID, "恢复", colors, false).Clicked() {
											enqueue(model.Command{Kind: model.CmdResumeReminder, TargetID: rem.ID})
										}
									}
									if rem.Status != model.ReminderCancelled {
										if uiQuietAction(c, "del-rem-"+rem.ID, "删除", colors, true).Clicked() {
											enqueue(model.Command{Kind: model.CmdDeleteReminder, TargetID: rem.ID})
										}
									}
								})
							})
						})
				}
			})
		})
	})
}

// --- 4. Settings Sheet (外观 / 当前 Agent 与模型 / 折叠高级区) ---

func (s *State) renderSettingsSheet(c *ui.Context, maxBodyH float32, colors palette, enqueue func(model.Command)) {
	themeIdx := 0
	switch strings.ToLower(strings.TrimSpace(s.config.Theme)) {
	case "light":
		themeIdx = 1
	case "dark":
		themeIdx = 2
	}

	ui.Column(c).FillWidth().Children(func() {
		s.renderSheetHeader(c, "设置", colors, nil)

		ui.Scroll(c).FillWidth().MaxHeight(maxBodyH).Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 16, 16).Gap(14).Children(func() {
				// 1. 外观
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					ui.Text(c, "外观").FontSize(12.5).Bold().TextColor(colors.TextMuted)
					nextIdx := themeIdx
					uiSegmentedControl(c, "theme-selector", &nextIdx, []string{"跟随系统", "浅色", "深色"}, colors)
					if nextIdx != themeIdx {
						nextTheme := "system"
						switch nextIdx {
						case 1:
							nextTheme = "light"
						case 2:
							nextTheme = "dark"
						}
						s.config.Theme = nextTheme
						updated := s.config
						enqueue(model.Command{
							Kind:   model.CmdUpdateConfig,
							Config: &updated,
						})
					}
				})

				// 2. 当前 Agent 与模型
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					ui.Text(c, "Agent 与模型").FontSize(12.5).Bold().TextColor(colors.TextMuted)

					agentName := s.activeAgentDisplayNameLocked()
					modelDisplay := strings.TrimSpace(s.config.Harness.Model)
					if modelDisplay == "" || strings.EqualFold(modelDisplay, defaultModelID) {
						modelDisplay = "CLI 默认"
					}
					if eff := strings.TrimSpace(s.config.Harness.Effort); eff != "" {
						modelDisplay += " · " + effortLabelZH(eff)
					}

					ui.Row(c).
						FillWidth().
						Padding(12, 14).
						Radius(10).
						Background(colors.Canvas).
						Border(1, colors.Border).
						AlignItems(ui.Center).
						Justify(ui.SpaceBetween).
						Gap(10).
						Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Text(c, agentName).FontSize(13.5).Bold().TextColor(colors.Text).MaxLines(1).Ellipsis("…")
								ui.Text(c, modelDisplay).FontSize(12).TextColor(colors.TextMuted).MaxLines(1).Ellipsis("…")
							})
							if uiCompactButton(c, "settings-open-agents", "切换", colors, false, false).Clicked() {
								s.activeOverlay = OverlayAgentPicker
								s.pickerAgentID = s.activeAgentIDLocked()
								s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
								s.triggerLazyProbeLocked(s.pickerAgentID, enqueue)
							}
						})

					// Optional gateway URL
					ui.Column(c).FillWidth().Gap(6).Children(func() {
						uiFieldRow(c, "settings-magpie-url", "网关地址（可选）", &s.magpieURLInput, "留空则直连", colors)
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							if s.settingsSaved != "" {
								ui.Text(c, s.settingsSaved).FontSize(11.5).TextColor(colors.Success)
							} else {
								ui.Spacer(c)
							}
							if uiCompactButton(c, "settings-save-gateway", "保存网关", colors, false, false).Clicked() {
								next := s.config.Harness
								next.MagpieURL = strings.TrimSpace(s.magpieURLInput)
								s.config.Harness = next
								s.settingsSaved = "已保存"
								enqueue(model.Command{
									Kind:    model.CmdSwitchHarness,
									Harness: &next,
								})
							}
						})
					})
				})

				ui.Divider(c).Background(colors.Border)

				// 3. Collapsed-by-default 高级 section
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					disc := ui.ButtonBase(c.Key("settings-toggle-advanced")).
						FillWidth().
						Padding(6, 6).
						Gap(6).
						Justify(ui.Start).
						AlignItems(ui.Center).
						Cursor(ui.CursorPointer).
						Radius(6)
					if disc.Hovered() {
						disc.Background(colors.SurfaceHover)
					}
					disc.Children(func() {
						deg := float32(0)
						if s.settingsAdvanced {
							deg = 90
						}
						uiChevron(c, deg, colors.TextDim)
						ui.Text(c, "高级").FontSize(12.5).TextColor(colors.TextMuted).NoWrap()
					})
					if disc.Clicked() {
						s.settingsAdvanced = !s.settingsAdvanced
					}

					if s.settingsAdvanced {
						segID := s.status.SegmentID
						if segID == "" {
							segID = s.segment.SegmentID
						}
						if segID == "" {
							segID = "—"
						}
						acpID := s.status.ACPSessionID
						if acpID == "" {
							acpID = s.segment.ACPSessionID
						}
						if acpID == "" {
							acpID = "—"
						}
						ipcAddr := s.status.IPCAddr
						if ipcAddr == "" {
							ipcAddr = "—"
						}
						browserState := "未启动"
						if s.status.BrowserConnected {
							browserState = "已连接"
						}

						ui.Column(c).
							FillWidth().
							Padding(12, 14).
							Radius(10).
							Background(colors.Canvas).
							Border(1, colors.Border).
							Gap(8).
							Children(func() {
								renderDiagRow(c, "段号", segID, colors)
								renderDiagRow(c, "会话", acpID, colors)
								renderDiagRow(c, "IPC", ipcAddr, colors)
								renderDiagRow(c, "浏览器", browserState, colors)

								ui.Row(c).FillWidth().Justify(ui.End).Padding(4, 0, 0, 0).Children(func() {
									if uiCompactButton(c, "settings-rotate-segment", "手动换段", colors, false, false).Clicked() {
										enqueue(model.Command{
											Kind:   model.CmdRotateSegment,
											Reason: "manual_from_settings",
										})
									}
								})
							})
					}
				})
			})
		})
	})
}

func renderDiagRow(c *ui.Context, label, value string, colors palette) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(colors.TextDim).NoWrap()
		ui.Text(c, value).FontSize(12).TextColor(colors.TextMuted).MaxLines(1).Ellipsis("…").Selectable()
	})
}
