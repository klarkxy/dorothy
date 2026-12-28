package ui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
	"dorothy/internal/persona"
)

func extractSegmentOrdinal(segID string, fallback int) int {
	trimmed := strings.TrimSpace(segID)
	if trimmed != "" {
		if idx := strings.LastIndexAny(trimmed, "-_#"); idx >= 0 && idx+1 < len(trimmed) {
			if n, err := strconv.Atoi(trimmed[idx+1:]); err == nil && n > 0 && n < 10000 {
				return n
			}
		}
	}
	return fallback
}

func (s *State) buildDisplayRowsLocked() []chatDisplayRow {
	now := s.now()
	hasStream := s.streamingActive || s.StreamingText != "" || s.StreamingThought != "" || len(s.StreamingPlan) > 0 || len(s.StreamingTools) > 0 || s.ActiveToolTitle != "" || s.status.Busy
	if len(s.messages) == 0 && !hasStream {
		return nil
	}

	rows := make([]chatDisplayRow, 0, len(s.messages)+5)
	var lastDay time.Time
	hasLastDay := false
	var lastMsgTS time.Time
	segCount := 0

	for i, msg := range s.messages {
		if !msg.Timestamp.IsZero() {
			lastMsgTS = msg.Timestamp
			if !hasLastDay || !sameLocalDay(lastDay, msg.Timestamp) {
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
		}
		key := msg.ID
		if key == "" {
			key = fmt.Sprintf("msg-%d", i)
		}
		segOrdinal := 0
		if msg.Kind == model.MessageKindSegment {
			segCount++
			segOrdinal = extractSegmentOrdinal(msg.SegmentID, segCount+1)
		}
		rows = append(rows, chatDisplayRow{
			kind:       chatRowMessage,
			key:        key,
			msg:        msg,
			segOrdinal: segOrdinal,
		})
	}

	if !s.dismissedWelcome && len(s.messages) > 0 && !hasStream && !lastMsgTS.IsZero() {
		if gap := now.Sub(lastMsgTS); gap >= welcomeGapThreshold {
			rows = append(rows, chatDisplayRow{
				kind:      chatRowWelcomeBack,
				key:       "__welcome_back__",
				awayGap:   gap,
				lastMsgTS: lastMsgTS,
			})
		}
	}

	if hasStream {
		rows = append(rows, chatDisplayRow{
			kind: chatRowStreaming,
			key:  "__streaming__",
		})
	}
	return rows
}

func (s *State) renderPageHeader(c *ui.Context, title string, colors palette, rightAction func()) {
	ui.Row(c).
		FillWidth().
		Height(52).
		Background(colors.Canvas).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Line).
		DragWindow().
		Padding(0, 8, 0, 8).
		Gap(2).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			if uiIconButton(c, "page-back", "返回对话", iconArrowLeft, iconBtnBar, colors, false).Clicked() {
				s.activeOverlay = OverlayNone
			}
			ui.Text(c, title).
				Font(fontDisplay).
				FontSize(16).
				FontWeight(600).
				TextColor(colors.Text).
				Margin(0, 0, 0, 4).
				Grow(1).
				NoWrap()
			if rightAction != nil {
				rightAction()
			}
			uiVSep(c, colors)
			uiWindowButtons(c, s.windowControls, colors)
		})
}

// --- 1. Agent & Model Picker Popover ---

func (s *State) renderAgentPickerPopover(c *ui.Context, colors palette, enqueue func(model.Command)) {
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

	isCurrentAgent := hasSelected && strings.EqualFold(activeID, selectedAgent.ID)
	currentModel := defaultModelID
	if isCurrentAgent && strings.TrimSpace(s.config.Harness.Model) != "" {
		currentModel = strings.TrimSpace(s.config.Harness.Model)
	}
	hasConcreteModel := isCurrentAgent && currentModel != "" && !strings.EqualFold(currentModel, defaultModelID)

	var efforts []string
	if hasSelected && selectedAgent.Installed && hasConcreteModel {
		efforts = effortsForConcreteModel(selectedAgent, currentModel)
	}
	currentEffort := strings.TrimSpace(s.pickerEffortDraft)
	if currentEffort == "" && isCurrentAgent {
		currentEffort = strings.TrimSpace(s.config.Harness.Effort)
	}
	if currentEffort == "" && hasSelected {
		currentEffort = strings.TrimSpace(selectedAgent.CurrentEffort)
	}

	_, winH := c.Size()
	// Keep the panel in one place as search results shrink or effort appears.
	// The composer can be any height (wrapped drafts, paths), so do not anchor
	// the dialog to an assumed composer height.
	panelH := min(float32(492), winH-40)
	colsH := panelH - 50
	if len(efforts) > 0 {
		colsH -= 108
	}
	ui.Overlay(c, func() {
		scrim := ui.Column(c.Key("picker-scrim")).
			Absolute().Left(0).Top(0).Right(0).Bottom(0).
			Background(colors.Scrim).Center().Padding(12).Modal()
		scrim.Children(func() {
			panel := ui.Column(c.Key("picker-panel")).
				FillWidth().MaxWidth(580).
				Background(colors.Surface).Border(1, colors.Line).
				Radius(16).Clip().Role(ui.RoleDialog).Label("Agent 与模型").
				Shadow(0, 12, 32, 0, colors.ShadowPop)

			panel.Children(func() {
				if s.pickerShowAddCustom {
					s.renderAddCustomAgentForm(c, colors, enqueue)
					return
				}
				ui.Row(c).FillWidth().Height(48).Shrink(0).Padding(0, 10, 0, 14).
					BorderWidth(0, 0, 1, 0).BorderColor(colors.Line).
					AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Icon(c, iconCPU).FontSize(17).TextColor(colors.Accent)
					ui.Text(c, "Agent 与模型").FontSize(14).FontWeight(600).TextColor(colors.Text)
					ui.Spacer(c)
					if uiButton(c, "picker-done", "完成", nil, btnQuiet, colors, false).Clicked() {
						s.closePickerLocked()
					}
				})
				s.renderAgentPickerColumns(c, installed, uninstalled, activeID, selectedAgent, hasSelected, currentModel, currentEffort, colsH, colors, enqueue)
				if len(efforts) > 0 {
					s.renderEffortSliderFooter(c, selectedAgent, efforts, currentEffort, colors, enqueue)
				}
			})

			if panel.PressedOutside() || scrim.OverlayShortcut(0, ui.KeyEscape) {
				if s.pickerShowAddCustom {
					s.pickerShowAddCustom = false
				} else {
					s.closePickerLocked()
				}
			}
		})
	})
}

func (s *State) renderEffortSliderFooter(
	c *ui.Context,
	selectedAgent model.DiscoveredAgent,
	efforts []string,
	currentEffort string,
	colors palette,
	enqueue func(model.Command),
) {
	effIdx := 0
	for i, ef := range efforts {
		if strings.EqualFold(currentEffort, ef) {
			effIdx = i
			break
		}
	}
	s.pickerEffortSlider = float64(effIdx)

	applyEffortIdx := func(idx int) {
		if idx < 0 || idx >= len(efforts) || idx == effIdx {
			return
		}
		eff := efforts[idx]
		s.pickerEffortDraft = eff
		s.pickerEffortSlider = float64(idx)
		next := s.config.Harness
		next.Kind = model.HarnessKind(selectedAgent.ID)
		next.Effort = eff
		s.config.Harness = next
		enqueue(model.Command{
			Kind:    model.CmdSwitchHarness,
			Harness: &next,
		})
	}

	ui.Column(c).
		FillWidth().
		BorderWidth(1, 0, 0, 0).
		BorderColor(colors.Line).
		Padding(12, 14).
		Gap(8).
		Height(108).
		Shrink(0).
		Children(func() {
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Gap(8).
				Children(func() {
					ui.Text(c, "思考强度").FontSize(11.5).TextColor(colors.Text2).NoWrap()
					ui.Text(c, effortLabelZH(efforts[effIdx])).
						FontSize(12).
						FontWeight(600).
						TextColor(colors.Accent).
						MaxLines(1).Ellipsis("…")
				})

			if len(efforts) >= 2 {
				maxIdx := float64(len(efforts) - 1)
				sl := ui.SliderBase(c.Key("picker-effort-slider-"+selectedAgent.ID), &s.pickerEffortSlider, 0, maxIdx).
					FillWidth().
					Height(20).
					PaddingX(8).
					Step(1).
					Label("思考强度").
					Cursor(ui.CursorPointer)

				frac := float32(s.pickerEffortSlider / maxIdx)
				frac = max(0, min(1, frac))
				nSteps := len(efforts)
				sl.Draw(func(p *ui.Painter, r ui.Rect) {
					trackX := r.X + 8
					trackW := max(1, r.W-16)
					trackY := r.Y + (r.H-4)/2
					p.Fill(ui.Rect{X: trackX, Y: trackY, W: trackW, H: 4}, colors.Surface2, 2)
					if frac > 0 {
						p.Fill(ui.Rect{X: trackX, Y: trackY, W: trackW * frac, H: 4}, colors.Accent, 2)
					}
					for i := 0; i < nSteps; i++ {
						tx := trackX + trackW*float32(i)/float32(nSteps-1)
						tickCol := colors.LineStrong
						if i <= effIdx {
							tickCol = colors.Accent
						}
						p.Fill(ui.Rect{X: tx - 2.5, Y: r.Y + (r.H-5)/2, W: 5, H: 5}, tickCol, 2.5)
					}
					kx := trackX + trackW*frac
					knob := ui.Rect{X: kx - 7, Y: r.Y + (r.H-14)/2, W: 14, H: 14}
					if !colors.Dark {
						p.Shadow(knob, 7, 0, 1, 3, 0, ui.Hex("#2B2127").Alpha(0.14))
					}
					p.Fill(knob, colors.Surface, 7)
					p.Stroke(knob, colors.Accent, 7, 1.5)
				})

				if sl.Changed() {
					nextIdx := int(math.Round(s.pickerEffortSlider))
					applyEffortIdx(nextIdx)
				}

				ui.Row(c).
					FillWidth().
					Justify(ui.SpaceBetween).
					AlignItems(ui.Center).
					PaddingX(2).
					Children(func() {
						for i, ef := range efforts {
							idx := i
							lbl := effortLabelZH(ef)
							btn := ui.ButtonBase(c.Key("picker-eff-lbl-"+selectedAgent.ID+"-"+ef)).
								Padding(2, 4).
								Radius(5).
								Label("思考强度 " + lbl).
								Cursor(ui.CursorPointer).
								Shrink(0)
							fg := colors.Text3
							if idx == effIdx {
								fg = colors.Accent
							} else if btn.Hovered() {
								fg = colors.Text
							}
							btn.Children(func() {
								t := ui.Text(c, lbl).FontSize(11).TextColor(fg).NoWrap()
								if idx == effIdx {
									t.FontWeight(600)
								}
							})
							if btn.Clicked() {
								applyEffortIdx(idx)
							}
						}
					})
			}
		})
}

func (s *State) renderAddCustomAgentForm(c *ui.Context, colors palette, enqueue func(model.Command)) {
	ui.Column(c).FillWidth().Padding(14, 14).Gap(10).Children(func() {
		ui.Text(c, "添加自定义 ACP").FontSize(13).FontWeight(500).TextColor(colors.Text)
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, "名称").FontSize(11.5).TextColor(colors.Text2)
			uiField(c, "custom-name", &s.customNameInput, "例如 My Agent", "名称", false, colors)
		})
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, "命令").FontSize(11.5).TextColor(colors.Text2)
			uiField(c, "custom-cmd", &s.customCmdInput, "例如 my-agent", "命令", true, colors)
		})
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, "参数（空格分隔）").FontSize(11.5).TextColor(colors.Text2)
			uiField(c, "custom-args", &s.customArgsInput, "例如 acp --stdio", "参数", true, colors)
		})

		if s.customFormError != "" {
			ui.Text(c, s.customFormError).FontSize(11.5).TextColor(colors.Danger)
		}

		ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
			if uiButton(c, "cancel-custom", "取消", nil, btnGhost, colors, false).Clicked() {
				s.pickerShowAddCustom = false
			}
			if uiButton(c, "submit-custom-agent", "添加", nil, btnPrimary, colors, false).Clicked() {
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

func (s *State) renderAgentPickerColumns(
	c *ui.Context,
	installed, uninstalled []model.DiscoveredAgent,
	activeID string,
	selectedAgent model.DiscoveredAgent,
	hasSelected bool,
	currentModel, currentEffort string,
	colsH float32,
	colors palette,
	enqueue func(model.Command),
) {
	winW, _ := c.Size()
	agentW := min(float32(172), (winW-24)*0.36)
	ui.Row(c).FillWidth().Height(colsH).AlignItems(ui.Stretch).Children(func() {
		// Left column: installed agents + collapsible uninstalled
		ui.Column(c).Width(agentW).Height(colsH).Background(colors.Canvas).Shrink(0).Children(func() {
			ui.Row(c).
				FillWidth().
				Padding(10, 14, 6, 14).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Shrink(0).
				Children(func() {
					ui.Text(c, "本机 Agent").FontSize(11.5).TextColor(colors.Text3).NoWrap()
					ui.Text(c, fmt.Sprintf("%d", len(installed))).
						FontSize(11.5).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						NoWrap()
				})

			ui.Scroll(c).Grow(1).Shrink(1).FillWidth().MinHeight(0).MaxHeight(colsH - 70).Children(func() {
				ui.Column(c).FillWidth().Padding(0, 6, 6, 6).Gap(1).Children(func() {
					if len(installed) == 0 {
						ui.Text(c, "未检测到 Agent，可在下方添加。").
							FontSize(12).
							TextColor(colors.Text3).
							Padding(8, 8)
					} else {
						for _, ag := range installed {
							agent := ag
							isFocused := strings.EqualFold(s.pickerAgentID, agent.ID)
							isActive := strings.EqualFold(activeID, agent.ID)

							ui.Row(c.Key("pick-agent-wrap-" + agent.ID)).
								FillWidth().
								AlignItems(ui.Center).
								Gap(2).
								Children(func() {
									row := ui.ButtonBase(c.Key("pick-agent-"+agent.ID)).
										Grow(1).
										MinWidth(0).
										MinHeight(32).
										Padding(4, 8).
										Radius(7).
										AlignItems(ui.Center).
										Gap(6).
										Cursor(ui.CursorPointer).
										Transition(uiColorTransition)

									switch {
									case isFocused:
										row.Background(colors.AccentSoft)
									case row.Hovered():
										row.Background(colors.Hover)
									}

									row.Children(func() {
										nameEl := ui.Text(c, agent.Name).Tooltip(agent.Name).MinWidth(0).
											FontSize(13).
											TextColor(colors.Text).
											Grow(1).
											MaxLines(1).
											Ellipsis("…")
										if isFocused {
											nameEl.FontWeight(600).TextColor(colors.Accent)
										}
										if isActive {
											ui.Icon(c, iconCheck).FontSize(14).TextColor(colors.Accent).Shrink(0)
										}
									})
									if row.Clicked() {
										if !strings.EqualFold(s.pickerAgentID, agent.ID) {
											s.pickerModelQuery = ""
										}
										s.pickerAgentID = agent.ID
										if strings.EqualFold(activeID, agent.ID) {
											s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
										} else {
											s.pickerEffortDraft = strings.TrimSpace(agent.CurrentEffort)
										}
										s.triggerLazyProbeLocked(agent.ID, enqueue)
									}

									if agent.Custom {
										if uiIconButtonStyled(c, "rm-custom-"+agent.ID, "移除", iconTrash, iconBtnSmall, colors, false, ui.Color{}, true).Clicked() {
											enqueue(model.Command{
												Kind:     model.CmdRemoveCustomAgent,
												TargetID: agent.ID,
											})
										}
									}
								})
						}
					}

					if len(uninstalled) > 0 {
						toggle := ui.ButtonBase(c.Key("toggle-uninstalled")).
							FillWidth().
							MinHeight(32).
							Padding(4, 8).
							Radius(7).
							AlignItems(ui.Center).
							Gap(6).
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)
						if toggle.Hovered() {
							toggle.Background(colors.Hover)
						}
						chev := iconChevronRight
						if s.pickerShowUninstalled {
							chev = iconChevronDown
						}
						toggle.Children(func() {
							ui.Text(c, fmt.Sprintf("未安装 %d 个", len(uninstalled))).
								FontSize(12.5).
								TextColor(colors.Text3).
								Grow(1).
								NoWrap()
							ui.Icon(c, chev).FontSize(14).TextColor(colors.Text3).Shrink(0)
						})
						if toggle.Clicked() {
							s.pickerShowUninstalled = !s.pickerShowUninstalled
						}

						if s.pickerShowUninstalled {
							for _, ag := range uninstalled {
								cmdHint := strings.TrimSpace(ag.Command)
								if len(ag.Args) > 0 {
									cmdHint += " " + strings.Join(ag.Args, " ")
								}
								ui.Row(c.Key("uninst-"+ag.ID)).
									FillWidth().
									Padding(4, 8).
									Tooltip(cmdHint).
									Children(func() {
										ui.Text(c, ag.Name).
											FontSize(12).
											TextColor(colors.Text3).
											MaxLines(1).
											Ellipsis("…")
									})
							}
						}
					}
				})
			})

			// Left column footer: + 自定义 Agent
			ui.Row(c).
				FillWidth().
				BorderWidth(1, 0, 0, 0).
				BorderColor(colors.Line).
				Padding(4, 6).
				Shrink(0).
				Children(func() {
					if uiButton(c, "toggle-add-custom", "自定义", iconPlus, btnGhost, colors, false).Clicked() {
						s.pickerShowAddCustom = true
						s.customFormError = ""
					}
				})
		})

		// Vertical hairline divider between columns
		ui.Box(c).Width(1).Background(colors.Line).Shrink(0)

		// Right column: selected agent's models + search
		ui.Column(c).Grow(1).MinWidth(0).MaxHeight(colsH).Children(func() {
			if !hasSelected || !selectedAgent.Installed {
				ui.Box(c).Fill().Center().Padding(16).Children(func() {
					hint := "选择左侧的 Agent，再选择模型。"
					if len(installed) == 0 {
						hint = "安装支持 ACP 的命令行工具，或点「自定义」填写本机命令。"
					}
					ui.Text(c, hint).FontSize(12.5).LineHeight(1.6).TextAlign(ui.Center).TextColor(colors.Text2)
				})
				return
			}

			isCurrentAgent := strings.EqualFold(activeID, selectedAgent.ID)
			models := normalizedAgentModels(selectedAgent)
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

			type filteredModel struct {
				opt  model.ModelOption
				info modelDisplayInfo
			}
			filtered := make([]filteredModel, 0, len(models))
			for _, m := range models {
				info := formatModelOption(m, selectedAgent.Name)
				if matchesModelQuery(info, s.pickerModelQuery) {
					filtered = append(filtered, filteredModel{opt: m, info: info})
				}
			}

			// Right column header with count + refresh icon button
			ui.Row(c).
				FillWidth().
				Padding(6, 8, 4, 12).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(6).
				Shrink(0).
				Children(func() {
					hdr := selectedAgent.Name + " 的模型"
					if strings.TrimSpace(s.pickerModelQuery) != "" {
						hdr = fmt.Sprintf("匹配 %d / %d", len(filtered), len(models))
					}
					ui.Text(c, hdr).MinWidth(0).
						FontSize(11.5).
						TextColor(colors.Text3).
						Grow(1).
						MaxLines(1).
						Ellipsis("…")
					if selectedAgent.Probing {
						uiPulseDot(c.Key("probe-pulse-"+selectedAgent.ID), colors.Accent, 5, true)
					} else {
						if uiIconButton(c, "probe-agent-"+selectedAgent.ID, "重新获取模型", iconRefresh, iconBtnSmall, colors, false).Clicked() {
							if s.probedOnOpen != nil {
								delete(s.probedOnOpen, strings.ToLower(selectedAgent.ID))
							}
							enqueue(model.Command{
								Kind:     model.CmdProbeAgent,
								TargetID: selectedAgent.ID,
							})
						}
					}
				})

			// Search bar for filtering models
			ui.Box(c).FillWidth().Padding(0, 8, 6, 8).Shrink(0).Children(func() {
				searchBox := ui.Row(c.Key("picker-model-search-box")).
					FillWidth().
					Height(30).
					Padding(0, 6, 0, 8).
					Gap(6).
					AlignItems(ui.Center).
					Radius(8).
					Background(colors.Canvas).
					Border(1, colors.Line)
				searchBox.Children(func() {
					ui.Icon(c, iconSearch).FontSize(13).TextColor(colors.Text3).Shrink(0)
					inp := ui.TextInputBase(c.Key("picker-model-search"), &s.pickerModelQuery).
						Grow(1).
						MinWidth(0).
						Placeholder("搜索模型…").
						Label("搜索模型").
						FontSize(12).
						TextColor(colors.Text)
					if inp.Focused() {
						searchBox.Border(1, colors.Accent)
					}
					if strings.TrimSpace(s.pickerModelQuery) != "" {
						if uiIconButton(c, "picker-model-search-clear", "清空搜索", iconX, iconBtnSmall, colors, false).Clicked() {
							s.pickerModelQuery = ""
						}
					}
				})
			})

			ui.Scroll(c).Shrink(1).FillWidth().MinHeight(0).MaxHeight(colsH - 72).Children(func() {
				ui.Column(c).FillWidth().Padding(0, 6, 6, 6).Gap(2).Children(func() {
					if selectedAgent.Probing {
						ui.Text(c, "正在获取模型…").FontSize(11.5).TextColor(colors.Text3).Padding(4, 8)
					}
					if selectedAgent.ProbeError != "" {
						ui.Text(c, "暂未获取到模型列表，可直接用 CLI 默认启动。").
							FontSize(11.5).
							TextColor(colors.Text3).
							Padding(4, 8)
					}
					if len(filtered) == 0 && strings.TrimSpace(s.pickerModelQuery) != "" {
						ui.Text(c, "没有匹配的模型").
							FontSize(12).
							TextColor(colors.Text3).
							Padding(12, 8)
					}

					for _, item := range filtered {
						m := item.opt
						info := item.info
						selected := isCurrentAgent && (strings.EqualFold(currentModel, m.ID) || (m.ID == defaultModelID && strings.TrimSpace(s.config.Harness.Model) == ""))

						btn := ui.ButtonBase(c.Key("pick-model-"+selectedAgent.ID+"-"+m.ID)).
							FillWidth().
							Padding(6, 8).
							Radius(7).
							Tooltip(m.ID).
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)

						switch {
						case selected:
							btn.Background(colors.AccentSoft)
						case btn.Hovered():
							btn.Background(colors.Hover)
						}

						btn.Children(func() {
							ui.Column(c).FillWidth().Gap(2).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
									lbl := ui.Text(c, info.Title).
										FontSize(13).
										TextColor(colors.Text).
										Grow(1).
										MinWidth(0).
										MaxLines(1).
										Ellipsis("…")
									if selected {
										lbl.FontWeight(600).TextColor(colors.Accent)
									}
									for _, bdg := range info.Badges {
										ui.Box(c).
											Padding(1, 5).
											Radius(4).
											Background(colors.AccentSoft).
											Shrink(0).
											Children(func() {
												ui.Text(c, bdg).FontSize(10).TextColor(colors.Accent).NoWrap()
											})
									}
									if selected {
										ui.Icon(c, iconCheck).FontSize(14).TextColor(colors.Accent).Shrink(0)
									}
								})
								if info.Subtitle != "" {
									ui.Text(c, info.Subtitle).
										FontSize(11).
										TextColor(colors.Text3).
										MaxLines(1).
										Ellipsis("…")
								}
							})
						})

						if btn.Clicked() {
							next := s.config.Harness
							next.Kind = model.HarnessKind(selectedAgent.ID)
							effs := effortsForConcreteModel(selectedAgent, m.ID)
							if m.ID == defaultModelID {
								next.Model = ""
								next.Effort = ""
							} else {
								next.Model = m.ID
								chosenEff := ""
								for _, ef := range effs {
									if strings.EqualFold(ef, currentEffort) {
										chosenEff = ef
										break
									}
								}
								if chosenEff == "" && len(effs) > 0 {
									for _, ef := range effs {
										if strings.EqualFold(ef, selectedAgent.CurrentEffort) {
											chosenEff = ef
											break
										}
									}
									if chosenEff == "" {
										chosenEff = effs[len(effs)/2]
									}
								}
								next.Effort = chosenEff
								s.pickerEffortDraft = chosenEff
							}
							s.config.Harness = next
							if m.ID == defaultModelID || len(effs) == 0 {
								s.closePickerLocked()
							}
							enqueue(model.Command{
								Kind:    model.CmdSwitchHarness,
								Harness: &next,
							})
						}
					}
				})
			})
		})
	})
}

// --- 2. Memory Page (约定 | 认知) ---

func (s *State) renderMemoryPage(c *ui.Context, colors palette, enqueue func(model.Command)) {
	agreements := s.activeAgreementsLocked()
	cognitions := s.activeCognitionsLocked()

	counts := []string{
		fmt.Sprintf("%d", len(agreements)),
		fmt.Sprintf("%d", len(cognitions)),
	}

	ui.Column(c).Fill().Background(colors.Canvas).Children(func() {
		s.renderPageHeader(c, "记忆", colors, func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
				autoDream := s.config.Dream.Enabled
				sw := ui.SwitchBase(c.Key("memory-auto-dream"), &autoDream).
					AlignItems(ui.Center).
					Gap(6).
					Padding(4, 6).
					Radius(8).
					Label("自动整理").
					Cursor(ui.CursorPointer).
					Transition(uiColorTransition).
					Shrink(0)
				hot := sw.Hovered() || sw.Pressed()
				if hot {
					sw.Background(colors.Hover)
				}
				checked := autoDream
				sw.Children(func() {
					ui.Text(c, "自动整理").FontSize(12).TextColor(colors.Text2).NoWrap()
					uiSwitchPill(c, checked, hot, colors)
				})
				if autoDream != s.config.Dream.Enabled {
					s.sendConfigPatch(func(cfg *model.AppConfig) {
						cfg.Dream.Enabled = autoDream
					}, enqueue)
				}
				if uiButton(c, "trigger-dream", "整理", nil, btnGhost, colors, false).Clicked() {
					enqueue(model.Command{Kind: model.CmdTriggerDream})
				}
			})
		})

		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 20, 16).Gap(14).Children(func() {
				uiSegmentedControl(c, "memory-subtabs", &s.memorySubTab, []string{"约定", "认知"}, counts, colors)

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
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		uiSectionLabel(c, "长期约定", fmt.Sprintf("%d 条", len(agreements)), colors)

		if len(agreements) == 0 {
			ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
				ui.Text(c, "还没有约定，对话中定下的规矩会记在这里。").FontSize(12.5).TextColor(colors.Text3)
			})
			return
		}

		uiCard(c, "agreements-card", colors).Children(func() {
			for i, agr := range agreements {
				if i > 0 {
					uiRowDivider(c, colors)
				}
				a := agr
				ui.Column(c.Key("agr-"+a.ID)).FillWidth().Padding(12, 14).Gap(6).Children(func() {
					ui.Text(c, a.Text).FontSize(13.5).LineHeight(1.6).TextColor(colors.Text).Selectable()

					quote := strings.TrimSpace(a.SourceQuote)
					if quote != "" {
						ui.Text(c, "原话：“"+quote+"”").
							FontSize(12).
							LineHeight(1.45).
							TextColor(colors.Text2).
							Selectable()
					}

					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						meta := formatMonthDayTime(a.CreatedAt)
						metaEl := ui.Text(c, meta).FontSize(11.5).TextColor(colors.Text3).FontFeatures("tnum")
						if a.SourceMsgID != "" {
							metaEl.Tooltip(a.SourceMsgID)
						}
						ui.Spacer(c)
						if uiIconButtonStyled(c, "del-agr-"+a.ID, "删除", iconTrash, iconBtnSmall, colors, false, ui.Color{}, true).Clicked() {
							enqueue(model.Command{
								Kind:     model.CmdRemoveAgreement,
								TargetID: a.ID,
							})
						}
					})
				})
			}
		})
	})
}

func (s *State) renderCognitionsList(c *ui.Context, cognitions []model.Cognition, colors palette, enqueue func(model.Command)) {
	meta := ""
	if !s.dream.LastDreamAt.IsZero() {
		meta = "上次整理 " + formatMonthDayTime(s.dream.LastDreamAt)
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		uiSectionLabel(c, "Dorothy 对你的了解", meta, colors)

		if strings.TrimSpace(s.dream.PendingAgreementNotes) != "" {
			ui.Column(c).
				FillWidth().
				Padding(10, 12).
				Radius(12).
				Background(colors.AccentSoft).
				Gap(3).
				Children(func() {
					ui.Text(c, "整理备注").FontSize(11.5).FontWeight(500).TextColor(colors.Accent)
					ui.Text(c, s.dream.PendingAgreementNotes).FontSize(12.5).LineHeight(1.5).TextColor(colors.Text).Selectable()
				})
		}

		if len(cognitions) == 0 {
			ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
				ui.Text(c, "还没有长期认知，日常交流中会慢慢沉淀。").FontSize(12.5).TextColor(colors.Text3)
			})
			return
		}

		uiCard(c, "cognitions-card", colors).Children(func() {
			for i, cog := range cognitions {
				if i > 0 {
					uiRowDivider(c, colors)
				}
				cg := cog
				expanded := s.expandedCognitionID == cg.ID

				ui.Column(c.Key("cog-"+cg.ID)).FillWidth().Padding(12, 14).Children(func() {
					bodyBtn := ui.ButtonBase(c.Key("cog-body-" + cg.ID)).
						FillWidth().
						Justify(ui.Start).
						AlignItems(ui.Start).
						Cursor(ui.CursorPointer).
						Children(func() {
							ui.Text(c, cg.Text).FontSize(13.5).LineHeight(1.6).TextColor(colors.Text)
						})
					if bodyBtn.Clicked() {
						if expanded {
							s.expandedCognitionID = ""
						} else {
							s.expandedCognitionID = cg.ID
						}
					}

					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Margin(6, 0, 0, 0).Children(func() {
						ui.Text(c, fmt.Sprintf("v%d", cg.Version)).
							Font(fontMono).
							FontSize(11).
							TextColor(colors.Text2).
							Padding(1, 5).
							Radius(4).
							Background(colors.Surface2).
							NoWrap()
						if !cg.UpdatedAt.IsZero() {
							ui.Text(c, formatMonthDayTime(cg.UpdatedAt)).
								FontSize(11.5).
								TextColor(colors.Text3).
								FontFeatures("tnum").
								NoWrap()
						}

						ui.Spacer(c)

						ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
							histLabel := "历史"
							if expanded {
								histLabel = "收起历史"
							}
							if uiIconButton(c, "hist-cog-"+cg.ID, histLabel, iconHistory, iconBtnSmall, colors, expanded).Clicked() {
								if expanded {
									s.expandedCognitionID = ""
								} else {
									s.expandedCognitionID = cg.ID
								}
							}

							pinLabel := "置顶"
							var pinTint ui.Color
							if cg.Pinned {
								pinLabel = "取消置顶"
								pinTint = colors.Accent
							}
							if uiIconButtonStyled(c, "pin-cog-"+cg.ID, pinLabel, iconPin, iconBtnSmall, colors, false, pinTint, false).Clicked() {
								nextPinned := !cg.Pinned
								enqueue(model.Command{
									Kind:     model.CmdPinCognition,
									TargetID: cg.ID,
									Pinned:   &nextPinned,
								})
							}

							if uiIconButtonStyled(c, "del-cog-"+cg.ID, "删除", iconTrash, iconBtnSmall, colors, false, ui.Color{}, true).Clicked() {
								enqueue(model.Command{
									Kind:     model.CmdRemoveCognition,
									TargetID: cg.ID,
								})
							}
						})
					})

					if expanded {
						s.renderCognitionHistoryTimeline(c, cg, colors)
					}
				})
			}
		})
	})
}

func (s *State) renderCognitionHistoryTimeline(c *ui.Context, cg model.Cognition, colors palette) {
	if len(cg.History) == 0 {
		ui.Text(c, "暂无更早版本").FontSize(12).TextColor(colors.Text3).Margin(10, 0, 2, 0)
		return
	}

	// Display newest revision first so the active version sits at the top.
	ordered := make([]model.CognitionVersion, len(cg.History))
	for i := range cg.History {
		ordered[i] = cg.History[len(cg.History)-1-i]
	}

	ui.Column(c).FillWidth().Margin(12, 0, 2, 0).Children(func() {
		for idx, ver := range ordered {
			isFirst := idx == 0
			isLast := idx == len(ordered)-1
			isCurrent := isFirst || ver.Version == cg.Version

			ui.Row(c.Key(fmt.Sprintf("ver-%s-%d", cg.ID, ver.Version))).
				FillWidth().
				AlignItems(ui.Stretch).
				Children(func() {
					// Left vertical timeline rail with dot
					ui.Box(c).Width(20).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
						cx := r.X + 7
						cy := r.Y + 10
						if !isFirst {
							p.Fill(ui.Rect{X: cx - 0.5, Y: r.Y, W: 1, H: cy - r.Y}, colors.LineStrong, 0)
						}
						if !isLast {
							p.Fill(ui.Rect{X: cx - 0.5, Y: cy, W: 1, H: r.Y + r.H - cy}, colors.LineStrong, 0)
						}
						dotRect := ui.Rect{X: cx - 4, Y: cy - 4, W: 8, H: 8}
						if isCurrent {
							p.Fill(dotRect, colors.Accent, 4)
						} else {
							p.Fill(dotRect, colors.Surface, 4)
							p.Stroke(dotRect, colors.LineStrong, 4, 1)
						}
					})

					padBottom := float32(12)
					if isLast {
						padBottom = 0
					}
					textCol := colors.Text2
					if isCurrent {
						textCol = colors.Text
					}

					ui.Column(c).Grow(1).MinWidth(0).Padding(0, 0, padBottom, 0).Gap(3).Children(func() {
						ui.Text(c, ver.Text).
							FontSize(12.5).
							LineHeight(1.5).
							TextColor(textCol).
							Selectable()

						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().Children(func() {
							ui.Text(c, fmt.Sprintf("v%d", ver.Version)).
								Font(fontMono).
								FontSize(11).
								TextColor(colors.Text2).
								Padding(0.5, 5).
								Radius(4).
								Background(colors.Surface2).
								NoWrap()

							var parts []string
							if r := strings.TrimSpace(ver.Reason); r != "" {
								parts = append(parts, r)
							}
							if !ver.UpdatedAt.IsZero() {
								parts = append(parts, ver.UpdatedAt.Local().Format("15:04"))
							}
							if len(parts) > 0 {
								ui.Text(c, strings.Join(parts, " · ")).
									FontSize(11.5).
									TextColor(colors.Text3).
									FontFeatures("tnum")
							}
						})
					})
				})
		}
	})
}

// --- 3. Reminders Page ---

func (s *State) renderRemindersPage(c *ui.Context, colors palette, enqueue func(model.Command)) {
	now := s.now()

	var pendingList, doneList []model.Reminder
	for _, r := range s.reminders {
		if r.Status == model.ReminderActive || r.Status == model.ReminderPaused {
			pendingList = append(pendingList, r)
		} else {
			doneList = append(doneList, r)
		}
	}

	ui.Column(c).Fill().Background(colors.Canvas).Children(func() {
		s.renderPageHeader(c, "提醒", colors, nil)

		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 20, 16).Gap(14).Children(func() {
				// Quick-add card
				uiCard(c, "rem-new-card", colors).Padding(12).Gap(10).Children(func() {
					uiField(c, "rem-text", &s.reminderTextInput, "要提醒什么", "提醒内容", false, colors)
					uiField(c, "rem-reply", &s.reminderUnlessReply, "收到整句就不提醒，例如「到了」（可选）", "此前收到这句回复就不提醒", false, colors)

					whenTrim := strings.TrimSpace(s.reminderWhenInput)
					showCustomInput := s.reminderCustomTimeOpen || (whenTrim != "" && whenTrim != "+30m" && whenTrim != "明天 09:00")

					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						if uiQChip(c, "rem-preset-30m", "30 分钟后", nil, !s.reminderCustomTimeOpen && whenTrim == "+30m", colors).Clicked() {
							s.reminderWhenInput = "+30m"
							s.reminderCustomTimeOpen = false
							s.reminderFormError = ""
						}
						if uiQChip(c, "rem-preset-tom9", "明天 09:00", nil, !s.reminderCustomTimeOpen && whenTrim == "明天 09:00", colors).Clicked() {
							s.reminderWhenInput = "明天 09:00"
							s.reminderCustomTimeOpen = false
							s.reminderFormError = ""
						}
						if uiQChip(c, "rem-preset-custom", "选时间", iconCalendar, showCustomInput, colors).Clicked() {
							s.reminderCustomTimeOpen = !s.reminderCustomTimeOpen
							s.reminderFormError = ""
						}
						ui.Spacer(c)
						if uiButton(c, "rem-add", "添加", nil, btnPrimary, colors, false).Clicked() {
							text := strings.TrimSpace(s.reminderTextInput)
							when := strings.TrimSpace(s.reminderWhenInput)
							if when == "" {
								when = "+30m"
							}
							if text == "" {
								s.reminderFormError = "请输入提醒内容"
							} else {
								fireAt, cronExpr, err := parseReminderSchedule(when, now)
								phrase, conditionErr := model.NormalizeReplyCondition(s.reminderUnlessReply, cronExpr)
								if err != nil {
									s.reminderFormError = err.Error()
								} else if conditionErr != nil {
									s.reminderFormError = conditionErr.Error()
								} else {
									s.reminderUnlessReply = ""
									s.reminderWhenInput = "+30m"
									s.reminderTextInput = ""
									s.reminderCustomTimeOpen = false
									s.reminderFormError = ""
									enqueue(model.Command{
										Kind:        model.CmdAddReminder,
										UnlessReply: phrase,
										Text:        text,
										FireAt:      fireAt,
										CronExpr:    cronExpr,
									})
								}
							}
						}
					})

					if showCustomInput {
						uiField(c, "rem-when", &s.reminderWhenInput, "例如 +30m、明天 09:00 或 0 9 * * *", "提醒时间", false, colors)
					}
					if s.reminderFormError != "" {
						ui.Text(c, s.reminderFormError).FontSize(11.5).TextColor(colors.Danger)
					}
				})

				if len(pendingList) == 0 && len(doneList) == 0 {
					ui.Box(c).FillWidth().Padding(28, 12).Center().Children(func() {
						ui.Text(c, "暂无提醒").FontSize(12.5).TextColor(colors.Text3)
					})
					return
				}

				if len(pendingList) > 0 {
					ui.Column(c).FillWidth().Gap(8).Children(func() {
						uiSectionLabel(c, "待提醒", fmt.Sprintf("%d", len(pendingList)), colors)
						uiCard(c, "rem-pending-card", colors).Children(func() {
							for i, item := range pendingList {
								if i > 0 {
									uiRowDivider(c, colors)
								}
								s.renderReminderRow(c, item, now, false, colors, enqueue)
							}
						})
					})
				}

				if len(doneList) > 0 {
					ui.Column(c).FillWidth().Gap(8).Children(func() {
						uiSectionLabel(c, "已结束", fmt.Sprintf("%d", len(doneList)), colors)
						uiCard(c, "rem-done-card", colors).Children(func() {
							for i, item := range doneList {
								if i > 0 {
									uiRowDivider(c, colors)
								}
								s.renderReminderRow(c, item, now, true, colors, enqueue)
							}
						})
					})
				}
			})
		})
	})
}

func (s *State) renderReminderRow(c *ui.Context, rem model.Reminder, now time.Time, done bool, colors palette, enqueue func(model.Command)) {
	hh, dd := formatReminderTimeParts(rem, now)
	statusText := formatReminderStatusLine(rem, now)

	primaryFg := colors.Text
	if done {
		primaryFg = colors.Text3
	}
	dotCol := colors.Text3
	if rem.Status == model.ReminderActive {
		dotCol = colors.Success
	}

	ui.Row(c.Key("rem-"+rem.ID)).
		FillWidth().
		Padding(12, 14).
		Gap(14).
		AlignItems(ui.Start).
		Children(func() {
			// Left tabular time column
			ui.Column(c).Width(84).Shrink(0).Children(func() {
				ui.Text(c, hh).
					FontSize(20).
					FontWeight(500).
					LineHeight(1.2).
					TextColor(primaryFg).
					FontFeatures("tnum").
					NoWrap()
				if dd != "" {
					ui.Text(c, dd).
						FontSize(11.5).
						TextColor(colors.Text3).
						Margin(2, 0, 0, 0).
						MaxLines(1).
						Ellipsis("…")
				}
			})

			// Right text + status + icon actions
			ui.Column(c).Grow(1).MinWidth(0).Children(func() {
				ui.Text(c, rem.Text).
					FontSize(13.5).
					LineHeight(1.5).
					TextColor(primaryFg).
					Selectable()
				if rem.UnlessReply != "" {
					ui.Text(c, "约定回复「"+rem.UnlessReply+"」").FontSize(11.5).TextColor(colors.Text2).Selectable()
				}

				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Margin(6, 0, 0, 0).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
						uiDot(c, dotCol, 6)
						ui.Text(c, statusText).FontSize(11.5).TextColor(colors.Text3).NoWrap()
					})

					ui.Spacer(c)

					ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
						switch rem.Status {
						case model.ReminderActive:
							if uiIconButton(c, "pause-rem-"+rem.ID, "暂停", iconPause, iconBtnSmall, colors, false).Clicked() {
								enqueue(model.Command{Kind: model.CmdPauseReminder, TargetID: rem.ID})
							}
						case model.ReminderPaused:
							if uiIconButton(c, "resume-rem-"+rem.ID, "恢复", iconPlay, iconBtnSmall, colors, false).Clicked() {
								enqueue(model.Command{Kind: model.CmdResumeReminder, TargetID: rem.ID})
							}
						}
						if rem.Status != model.ReminderCancelled {
							if uiIconButtonStyled(c, "del-rem-"+rem.ID, "删除", iconTrash, iconBtnSmall, colors, false, ui.Color{}, true).Clicked() {
								enqueue(model.Command{Kind: model.CmdDeleteReminder, TargetID: rem.ID})
							}
						}
					})
				})
			})
		})
}

// --- 4. Settings Page (v2) ---

func (s *State) renderSettingsPage(c *ui.Context, colors palette, enqueue func(model.Command)) {
	themeIdx := 0
	switch strings.ToLower(strings.TrimSpace(s.config.Theme)) {
	case "light":
		themeIdx = 1
	case "dark":
		themeIdx = 2
	}

	fontSize := model.ClampFontSize(s.config.FontSize)
	fontLabel := chatFontLabel(s.config.FontFamily)

	agentID := s.activeAgentIDLocked()
	agentName := s.activeAgentDisplayNameLocked()
	modelDisplay := s.displayModelNameLocked(agentID, s.config.Harness.Model)
	if strings.TrimSpace(s.config.Harness.Model) != "" && !strings.EqualFold(strings.TrimSpace(s.config.Harness.Model), defaultModelID) {
		if eff := strings.TrimSpace(s.config.Harness.Effort); eff != "" {
			modelDisplay += " · 思考 " + effortLabelZH(eff)
		}
	}

	ui.Column(c).Fill().Background(colors.Canvas).Children(func() {
		s.renderPageHeader(c, "设置", colors, nil)

		ui.Scroll(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 20, 16).Gap(14).Children(func() {
				// 1. 桃乐丝（称呼与人设）
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					uiSectionLabel(c, "桃乐丝", "", colors)
					addrDirty := model.NormalizeAddress(s.addressInput) != model.NormalizeAddress(s.config.Address)
					uiCard(c, "settings-persona-card", colors).Children(func() {
						// Row 1: 她怎么称呼你
						ui.Column(c).FillWidth().Padding(10, 14).Gap(6).Children(func() {
							ui.Text(c, "她怎么称呼你").FontSize(12.5).TextColor(colors.Text2).NoWrap()
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								box := ui.Row(c.Key("settings-address-box")).
									Grow(1).
									MinWidth(0).
									Height(34).
									PaddingX(11).
									AlignItems(ui.Center).
									Background(colors.Canvas).
									Radius(9).
									Transition(uiColorTransition)
								border := colors.LineStrong
								wasFocused := s.addressFocused
								nowFocused := false
								box.Children(func() {
									in := ui.TextInputBase(c.Key("settings-address"), &s.addressInput).
										Grow(1).
										Placeholder(model.DefaultAddress).
										Label("称呼").
										FontSize(13).
										TextColor(colors.Text)
									nowFocused = in.Focused()
									if nowFocused {
										border = colors.Accent
									}
									in.OnTextKey(func(k ui.TextKey) bool {
										if k.Key != ui.KeyEnter || k.Mods != 0 {
											return false
										}
										nextAddr := model.NormalizeAddress(k.Text())
										k.SetText(nextAddr)
										var cmd model.Command
										s.mu.Lock()
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.Address = nextAddr
										}, func(c model.Command) {
											cmd = c
										})
										s.mu.Unlock()
										if cmd.Kind != "" {
											s.sendCommands([]model.Command{cmd})
										}
										return true
									})
								})
								box.Border(1, border)
								s.addressFocused = nowFocused
								if addrDirty {
									save := uiButton(c, "settings-save-address", "保存称呼", nil, btnQuiet, colors, false)
									if (wasFocused && !nowFocused) || save.Clicked() {
										nextAddr := model.NormalizeAddress(s.addressInput)
										s.addressInput = nextAddr
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.Address = nextAddr
										}, enqueue)
									}
								}
							})
						})

						uiRowDivider(c, colors)

						// Row 2: 可展开人设编辑
						isCustomPersona := strings.TrimSpace(s.config.Persona) != ""
						personaStatus := "默认"
						personaStatusColor := colors.Text3
						if isCustomPersona {
							personaStatus = "已自定义"
							personaStatusColor = colors.Accent
						}
						if strings.TrimSpace(s.personaInput) != strings.TrimSpace(effectivePersona(s.config)) {
							personaStatus = "未保存"
							personaStatusColor = colors.Accent
						}
						personaChev := iconChevronRight
						if s.settingsPersonaOpen {
							personaChev = iconChevronDown
						}
						personaToggle := ui.ButtonBase(c.Key("settings-toggle-persona")).
							FillWidth().
							MinHeight(46).
							Padding(10, 14).
							Gap(10).
							AlignItems(ui.Center).
							Label("人设").
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)
						if personaToggle.Hovered() {
							personaToggle.Background(colors.Hover)
						}
						personaToggle.Children(func() {
							ui.Text(c, "人设").FontSize(13.5).TextColor(colors.Text).Grow(1).NoWrap()
							ui.Text(c, personaStatus).FontSize(12).TextColor(personaStatusColor).NoWrap()
							ui.Icon(c, personaChev).FontSize(16).TextColor(colors.Text3).Shrink(0)
						})
						if personaToggle.Clicked() {
							s.settingsPersonaOpen = !s.settingsPersonaOpen
						}

						if s.settingsPersonaOpen {
							uiRowDivider(c, colors)
							savedEffective := strings.TrimSpace(effectivePersona(s.config))
							draftNorm := model.NormalizePersona(s.personaInput)
							runeCount := len([]rune(s.personaInput))
							canSave := draftNorm != savedEffective && runeCount <= model.MaxPersonaRunes
							canReset := isCustomPersona || draftNorm != strings.TrimSpace(persona.DefaultPersona)

							ui.Column(c).FillWidth().Padding(10, 14, 12, 14).Gap(8).Children(func() {
								ui.Text(c, "决定桃乐丝的性格、口吻与和你相处的方式，保存后会同步写入工作区。").
									FontSize(12).
									LineHeight(1.45).
									TextColor(colors.Text3)

								box := ui.Box(c.Key("settings-persona-box")).
									FillWidth().
									Padding(8, 10).
									Background(colors.Canvas).
									Radius(9).
									Transition(uiColorTransition)
								border := colors.LineStrong
								box.Children(func() {
									ta := ui.TextAreaBase(c.Key("settings-persona-input"), &s.personaInput).
										FillWidth().
										Label("人设内容").
										Placeholder("写下桃乐丝的性格、说话方式与相处约定…").
										FontSize(12.5).
										LineHeight(1.55).
										TextColor(colors.Text).
										MinHeight(124).
										MaxHeight(220)
									if ta.Focused() {
										border = colors.Accent
									}
								})
								box.Border(1, border)

								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
									countColor := colors.Text3
									if runeCount > model.MaxPersonaRunes {
										countColor = colors.Danger
									}
									ui.Text(c, fmt.Sprintf("%d / %d", runeCount, model.MaxPersonaRunes)).
										FontSize(11.5).
										TextColor(countColor).
										FontFeatures("tnum").
										NoWrap()
									ui.Spacer(c)
									if uiButton(c, "settings-persona-reset", "恢复默认", nil, btnGhost, colors, !canReset).Clicked() && canReset {
										s.personaInput = persona.DefaultPersona
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.Persona = ""
										}, enqueue)
									}
									if uiButton(c, "settings-persona-save", "保存人设", nil, btnPrimary, colors, !canSave).Clicked() && canSave {
										nextPersona := draftNorm
										if nextPersona == strings.TrimSpace(persona.DefaultPersona) {
											nextPersona = ""
										}
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.Persona = nextPersona
										}, enqueue)
										s.personaInput = effectivePersona(s.config)
									}
								})
							})
						}
					})
				})

				// 2. 外观
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					uiSectionLabel(c, "外观", "", colors)
					nextIdx := themeIdx
					uiSegmentedControl(c, "theme-selector", &nextIdx, []string{"跟随系统", "浅色", "深色"}, nil, colors)
					if nextIdx != themeIdx {
						nextTheme := "system"
						switch nextIdx {
						case 1:
							nextTheme = "light"
						case 2:
							nextTheme = "dark"
						}
						s.sendConfigPatch(func(cfg *model.AppConfig) {
							cfg.Theme = nextTheme
						}, enqueue)
					}

					uiCard(c, "settings-appearance-card", colors).Children(func() {
						// 对话字号 stepper
						ui.Row(c).
							FillWidth().
							MinHeight(46).
							Padding(10, 14).
							Gap(10).
							AlignItems(ui.Center).
							Children(func() {
								ui.Text(c, "对话字号").FontSize(13.5).TextColor(colors.Text).Grow(1).NoWrap()
								ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
									canDec := fontSize > model.MinFontSize
									decBtn := uiIconButton(c, "settings-font-dec", "减小字号", iconMinus, iconBtnSmall, colors, false).Disabled(!canDec)
									if !canDec {
										decBtn.Opacity(0.4)
									}
									if decBtn.Clicked() && canDec {
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.FontSize = fontSize - 1
										}, enqueue)
									}

									ui.Box(c).MinWidth(34).Center().Children(func() {
										ui.Text(c, fmt.Sprintf("%d", fontSize)).
											FontSize(13).
											FontWeight(500).
											TextColor(colors.Text).
											FontFeatures("tnum").
											NoWrap()
									})

									canInc := fontSize < model.MaxFontSize
									incBtn := uiIconButton(c, "settings-font-inc", "增大字号", iconPlus, iconBtnSmall, colors, false).Disabled(!canInc)
									if !canInc {
										incBtn.Opacity(0.4)
									}
									if incBtn.Clicked() && canInc {
										s.sendConfigPatch(func(cfg *model.AppConfig) {
											cfg.FontSize = fontSize + 1
										}, enqueue)
									}
								})
							})

						uiRowDivider(c, colors)

						// Preview each typeface before applying a choice.
						fontBtn := ui.ButtonBase(c.Key("settings-font-family")).
							FillWidth().
							MinHeight(46).
							Padding(10, 14).
							Gap(8).
							AlignItems(ui.Center).
							Label("对话字体").
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)
						if fontBtn.Hovered() || fontBtn.Pressed() {
							fontBtn.Background(colors.Hover)
						}
						fontBtn.Children(func() {
							ui.Text(c, "对话字体").FontSize(13.5).TextColor(colors.Text).Grow(1).NoWrap()
							ui.Text(c, fontLabel).Font(resolveChatFontStack(s.config.FontFamily)).FontSize(12.5).TextColor(colors.Text2).MaxLines(1).Ellipsis("…")
							chev := iconChevronRight
							if s.settingsFontsOpen {
								chev = iconChevronDown
							}
							ui.Icon(c, chev).FontSize(16).TextColor(colors.Text3).Shrink(0)
						})
						if fontBtn.Clicked() {
							s.settingsFontsOpen = !s.settingsFontsOpen
						}
						if s.settingsFontsOpen {
							uiRowDivider(c, colors)
							for _, opt := range chatFontOptions {
								active := opt.label == fontLabel
								row := ui.ButtonBase(c.Key("font-" + opt.id)).FillWidth().Height(38).PaddingX(14).
									AlignItems(ui.Center).Gap(10).Label("选择字体 " + opt.label).Cursor(ui.CursorPointer)
								if row.Hovered() || active {
									row.Background(colors.AccentSoft)
								}
								row.Children(func() {
									ui.Text(c, opt.label).FontSize(12).TextColor(colors.Text2).Width(68)
									ui.Text(c, "你好，桃乐丝").Font(opt.stack).FontSize(float32(fontSize)).TextColor(colors.Text).Grow(1).MaxLines(1)
									if active {
										ui.Icon(c, iconCheck).FontSize(16).TextColor(colors.Accent)
									}
								})
								if row.Clicked() {
									s.settingsFontsOpen = false
									if !active {
										s.sendConfigPatch(func(cfg *model.AppConfig) { cfg.FontFamily = opt.id }, enqueue)
									}
								}
							}
						}
					})
				})

				// 3. 办事
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					uiSectionLabel(c, "办事", "", colors)
					uiCard(c, "settings-work-card", colors).Children(func() {
						showThought := s.config.ShowThought
						renderSettingsToggleRow(c, "settings-show-thought", "显示思考过程", "回复上方可展开，默认收起", &showThought, colors)
						if showThought != s.config.ShowThought {
							s.sendConfigPatch(func(cfg *model.AppConfig) {
								cfg.ShowThought = showThought
							}, enqueue)
						}

						uiRowDivider(c, colors)

						sysNotif := s.config.SystemNotifications
						renderSettingsToggleRow(c, "settings-sys-notif", "系统通知", "窗口不在前台时，提醒和提问会弹通知", &sysNotif, colors)
						if sysNotif != s.config.SystemNotifications {
							s.sendConfigPatch(func(cfg *model.AppConfig) {
								cfg.SystemNotifications = sysNotif
							}, enqueue)
						}

						uiRowDivider(c, colors)

						enableDeep := s.config.EnableDeepUI
						renderSettingsToggleRow(c, "settings-deep-ui", "图表卡片", "让她用表格、图表、流程图回答", &enableDeep, colors)
						if enableDeep != s.config.EnableDeepUI {
							s.sendConfigPatch(func(cfg *model.AppConfig) {
								cfg.EnableDeepUI = enableDeep
							}, enqueue)
						}
					})
				})

				// 4. 大脑
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					uiSectionLabel(c, "大脑", "", colors)
					uiCard(c, "settings-brain-card", colors).Children(func() {
						brainBtn := ui.ButtonBase(c.Key("settings-open-agents")).
							FillWidth().
							MinHeight(54).
							Padding(12, 14).
							Gap(12).
							AlignItems(ui.Center).
							Label(agentName).
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)
						if brainBtn.Hovered() {
							brainBtn.Background(colors.Hover)
						}
						brainBtn.Children(func() {
							uiSeal(c, agentMonogram(agentName, agentID), 32, 13, colors.Surface2, colors.Text, false)
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Text(c, agentName).FontSize(13.5).TextColor(colors.Text).MaxLines(1).Ellipsis("…")
								ui.Text(c, modelDisplay).
									Font(fontMono).
									FontSize(12).
									TextColor(colors.Text3).
									MaxLines(1).
									Ellipsis("…")
							})
							ui.Icon(c, iconChevronRight).FontSize(16).TextColor(colors.Text3).Shrink(0)
						})
						if brainBtn.Clicked() {
							s.openPickerLocked(enqueue)
						}

						uiRowDivider(c, colors)

						advBtn := ui.ButtonBase(c.Key("settings-toggle-advanced")).
							FillWidth().
							MinHeight(48).
							Padding(11, 14).
							Gap(10).
							AlignItems(ui.Center).
							Label("高级").
							Cursor(ui.CursorPointer).
							Transition(uiColorTransition)
						if advBtn.Hovered() {
							advBtn.Background(colors.Hover)
						}
						advChev := iconChevronRight
						if s.settingsAdvanced {
							advChev = iconChevronDown
						}
						advBtn.Children(func() {
							ui.Text(c, "高级").FontSize(13.5).TextColor(colors.Text).Grow(1).NoWrap()
							ui.Text(c, "网关 · 数据目录 · 诊断").FontSize(12).TextColor(colors.Text3).NoWrap()
							ui.Icon(c, advChev).FontSize(16).TextColor(colors.Text3).Shrink(0)
						})
						if advBtn.Clicked() {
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

							uiRowDivider(c, colors)
							ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
								ui.Column(c).FillWidth().Gap(6).Children(func() {
									ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
										ui.Text(c, "网关地址").FontSize(12.5).TextColor(colors.Text).NoWrap()
										ui.Text(c, "可选").FontSize(11.5).TextColor(colors.Text3).NoWrap()
										ui.Spacer(c)
										if s.settingsSaved != "" && s.magpieURLInput == s.config.Harness.MagpieURL {
											ui.Text(c, s.settingsSaved).FontSize(11.5).TextColor(colors.Success).NoWrap()
										}
									})
									dirty := strings.TrimSpace(s.magpieURLInput) != strings.TrimSpace(s.config.Harness.MagpieURL)
									ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
										ui.Box(c).Grow(1).MinWidth(0).Children(func() {
											uiField(c, "settings-magpie-url", &s.magpieURLInput, "留空则直连", "网关地址", true, colors)
										})
										if uiButton(c, "settings-save-gateway", "保存", nil, btnQuiet, colors, !dirty).Clicked() && dirty {
											next := s.config.Harness
											next.MagpieURL = strings.TrimSpace(s.magpieURLInput)
											s.config.Harness = next
											s.magpieURLInput = next.MagpieURL
											s.settingsSaved = "已保存"
											enqueue(model.Command{
												Kind:    model.CmdSwitchHarness,
												Harness: &next,
											})
										}
									})
								})

								if strings.TrimSpace(s.config.DataDir) != "" {
									renderDiagRow(c, "数据目录", s.config.DataDir, colors)
								}
								renderDiagRow(c, "段号", segID, colors)
								renderDiagRow(c, "会话", acpID, colors)
								renderDiagRow(c, "IPC", ipcAddr, colors)
								renderDiagRow(c, "浏览器", browserState, colors)

								ui.Row(c).FillWidth().Justify(ui.End).Padding(4, 0, 0, 0).Children(func() {
									if uiButton(c, "settings-rotate-segment", "手动换段", nil, btnQuiet, colors, false).Clicked() {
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
	})
}

func renderSettingsToggleRow(c *ui.Context, key, title, subtitle string, on *bool, colors palette) {
	sw := ui.SwitchBase(c.Key(key), on).
		FillWidth().
		MinHeight(52).
		Padding(10, 14).
		Gap(12).
		AlignItems(ui.Center).
		Label(title).
		Cursor(ui.CursorPointer).
		Transition(uiColorTransition)
	hot := sw.Hovered() || sw.Pressed()
	if hot {
		sw.Background(colors.Hover)
	}
	checked := *on
	sw.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, title).FontSize(13.5).TextColor(colors.Text).NoWrap()
			ui.Text(c, subtitle).FontSize(12).LineHeight(1.4).TextColor(colors.Text3)
		})
		uiSwitchPill(c, checked, hot, colors)
	})
}

func renderDiagRow(c *ui.Context, label, value string, colors palette) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(colors.Text3).NoWrap()
		ui.Text(c, value).
			Font(fontMono).
			FontSize(12).
			TextColor(colors.Text2).
			MaxLines(1).
			Ellipsis("…").
			Selectable()
	})
}
