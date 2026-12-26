package ui

import (
	"fmt"

	"github.com/egoist/mygo/ui"
)

// renderWorkbenchCatalogShelf renders the 236px collapsible categorized App
// Directory matching docs/design/desktop-workbench/screens/01 & 02.
func (s *State) renderWorkbenchCatalogShelf(c *ui.Context, colors palette, sb SidebarSnapshot, proj ViewSnapshotProjection, dark bool, shelfWidth float32, deferAction func(func())) {
	if s.sidebar == nil {
		return
	}
	if shelfWidth <= 0 {
		shelfWidth = CatalogWidth
	}
	cat := s.sidebar.BuildCatalogSnapshot(s.selectedWorkspaceID)
	searchVal := cat.Query
	focusSearch := s.sidebar.consumeCatalogSearchFocus()

	openEntry := func(appID string) {
		id := appID
		deferAction(func() {
			if _, isSys := LookupSystemAppSpec(id); isSys {
				_, _ = s.OpenSystemApp(id)
				return
			}
			_, _ = s.OpenSideApp(id)
		})
	}

	ui.Column(c.Key("workbench-catalog-shelf")).
		Width(shelfWidth).
		FillHeight().
		Background(colors.Surface).
		BorderWidth(0, 1, 0, 0).
		BorderColor(colors.Line).
		Shrink(0).
		Clip().
		Children(func() {
			// 48px aligned header: "应用目录" + "< 收起"
			uiTopBarShell(c, "catalog-topbar", colors, func() {
				ui.Row(c).Grow(1).MinWidth(0).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconFolder).FontSize(15).TextColor(colors.Accent).Shrink(0)
					ui.Text(c, "应用目录").FontSize(13.5).FontWeight(600).TextColor(colors.Text).NoWrap()
				})
				collapseBtn := ui.ButtonBase(c.Key("catalog-collapse-btn")).
					Height(26).
					PaddingX(6).
					Gap(2).
					AlignItems(ui.Center).
					Radius(WorkbenchRadiusSM).
					Label("收起目录").
					Tooltip("收起应用目录进入专注态").
					Cursor(ui.CursorPointer).
					Transition(uiColorTransition).
					Shrink(0)
				fg := colors.Text3
				if collapseBtn.Hovered() || collapseBtn.Pressed() {
					collapseBtn.Background(colors.Surface2)
					fg = colors.Text
				}
				collapseBtn.Children(func() {
					ui.Icon(c, iconChevronLeft).FontSize(13).TextColor(fg).Shrink(0)
					ui.Text(c, "收起").FontSize(11.5).TextColor(fg).NoWrap()
				})
				if collapseBtn.Clicked() {
					s.sidebar.SetCatalogCollapsed(true)
				}
			})

			// 34px Search field + 30px Segmented Scope ("本工作区" / "全部")
			ui.Column(c.Key("catalog-filter-zone")).
				FillWidth().
				Padding(WorkbenchSpaceSM, WorkbenchSpaceMD).
				Gap(WorkbenchSpaceSM).
				BorderWidth(0, 0, 1, 0).
				BorderColor(colors.Line).
				Shrink(0).
				Children(func() {
					searchBox := ui.Row(c.Key("catalog-search-box")).
						FillWidth().
						Height(CatalogSearchHeight).
						PaddingX(WorkbenchSpaceSM).
						Gap(6).
						AlignItems(ui.Center).
						Background(colors.Canvas).
						Radius(WorkbenchRadiusDefault)
					searchBorder := colors.Line
					searchBox.Children(func() {
						ui.Icon(c, iconSearch).FontSize(13).TextColor(colors.Text3).Shrink(0)
						in := ui.TextInputBase(c.Key("catalog-search-input"), &searchVal).
							Grow(1).
							MinWidth(0).
							Label("筛选应用").
							Placeholder("筛选应用...").
							FontSize(12).
							TextColor(colors.Text)
						if focusSearch {
							in.Focus()
						}
						if in.Focused() {
							searchBorder = colors.Accent
						}
						ui.Box(c).
							Padding(1, 5).
							Radius(4).
							Background(colors.Surface).
							Border(1, colors.Line).
							Shrink(0).
							Children(func() {
								ui.Text(c, catalogSearchShortcutLabel()).FontSize(10.5).TextColor(colors.Text3).NoWrap()
							})
					})
					searchBox.Border(1, searchBorder)
					if searchVal != cat.Query {
						s.sidebar.SetCatalogSearchQuery(searchVal)
					}

					scopeIdx := 1
					if cat.Scope == CatalogScopeWorkspace {
						scopeIdx = 0
					}
					prevScopeIdx := scopeIdx
					ui.Row(c.Key("catalog-scope-bar")).
						FillWidth().
						Height(CatalogScopeHeight).
						Padding(2).
						Gap(2).
						Radius(WorkbenchRadiusDefault).
						Background(colors.Surface2).
						AlignItems(ui.Center).
						Children(func() {
							scopeLabels := []string{
								fmt.Sprintf("本工作区 (%d)", cat.WorkspaceCount),
								fmt.Sprintf("全部 (%d)", cat.AllCount),
							}
							for i, lbl := range scopeLabels {
								idx := i
								selected := scopeIdx == idx
								tab := ui.ButtonBase(c.Key(fmt.Sprintf("catalog-scope-%d", idx))).
									Grow(1).
									FillHeight().
									Center().
									Radius(WorkbenchRadiusSM).
									Label(lbl).
									Cursor(ui.CursorPointer).
									Transition(uiColorTransition)
								fg := colors.Text2
								if selected {
									fg = colors.Text
									tab.Background(colors.Surface).Border(1, colors.Line)
								} else if tab.Hovered() {
									fg = colors.Text
								}
								tab.Children(func() {
									t := ui.Text(c, lbl).FontSize(11).TextColor(fg).FontFeatures("tnum").NoWrap()
									if selected {
										t.FontWeight(500)
									}
								})
								if tab.Clicked() {
									scopeIdx = idx
								}
							}
						})
					if scopeIdx != prevScopeIdx {
						if scopeIdx == 0 {
							s.sidebar.SetCatalogScope(CatalogScopeWorkspace)
						} else {
							s.sidebar.SetCatalogScope(CatalogScopeAll)
						}
					}
				})

			// Scrollable Categorized Tree (unified 16px left indent slot)
			ui.Scroll(c.Key("catalog-tree-scroll")).
				FillWidth().
				Grow(1).
				MinHeight(0).
				Padding(WorkbenchSpaceSM, WorkbenchSpaceSM).
				Gap(WorkbenchSpaceMD).
				Children(func() {
					// Group 1: 已打开 (N) + 回收非活跃
					s.renderCatalogOpenGroup(c, colors, cat, openEntry, deferAction)

					// Group 2: 已固定 · 休眠 (N)
					if len(cat.PinnedDormantItems) > 0 {
						s.renderCatalogPinnedGroup(c, colors, cat.PinnedDormantItems, openEntry)
					}

					// Group 3: 系统 App (N)
					s.renderCatalogCategoryGroup(c, colors, catalogGroupSystem, "系统 App", cat.SystemItems, cat.OpenItems, cat.Query != "", openEntry)

					// Group 4: MCP Apps (N)
					if len(cat.MCPItems) > 0 {
						s.renderCatalogCategoryGroup(c, colors, catalogGroupMCP, "MCP Apps", cat.MCPItems, cat.OpenItems, cat.Query != "", openEntry)
					}

					// Group 5: 外部网页与详情 (N)
					if len(cat.ExternalItems) > 0 {
						s.renderCatalogCategoryGroup(c, colors, catalogGroupExternal, "外部网页与详情", cat.ExternalItems, cat.OpenItems, cat.Query != "", openEntry)
					}
				})

			// Fixed Bottom Bar: "+ 接入网页 / MCP" & "设置"
			ui.Row(c.Key("catalog-bottom-bar")).
				FillWidth().
				Padding(WorkbenchSpaceSM, WorkbenchSpaceMD).
				BorderWidth(1, 0, 0, 0).
				BorderColor(colors.Line).
				Background(colors.Surface).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(4).
				Shrink(0).
				Children(func() {
					connectBtn := ui.ButtonBase(c.Key("catalog-connect-btn")).
						Height(28).
						PaddingX(6).
						Gap(4).
						AlignItems(ui.Center).
						Radius(WorkbenchRadiusSM).
						Label("接入网页 / MCP").
						Cursor(ui.CursorPointer).
						Transition(uiColorTransition)
					if connectBtn.Hovered() || connectBtn.Pressed() {
						connectBtn.Background(colors.AccentSoft)
					}
					connectBtn.Children(func() {
						ui.Icon(c, iconPlus).FontSize(13).TextColor(colors.Accent).Shrink(0)
						ui.Text(c, "接入网页 / MCP").FontSize(11.5).FontWeight(500).TextColor(colors.Accent).NoWrap()
					})
					if connectBtn.Clicked() {
						s.sidebar.mu.Lock()
						s.sidebar.connectPopoverOpen = !s.sidebar.connectPopoverOpen
						s.sidebar.mu.Unlock()
					}

					setBtn := ui.ButtonBase(c.Key("catalog-settings-btn")).
						Height(28).
						PaddingX(6).
						Gap(4).
						AlignItems(ui.Center).
						Radius(WorkbenchRadiusSM).
						Label("设置").
						Tooltip("打开设置").
						Cursor(ui.CursorPointer).
						Transition(uiColorTransition).
						Shrink(0)
					setFg := colors.Text2
					if sb.ActiveAppID == SystemAppSettingsID {
						setBtn.Background(colors.AccentSoft)
						setFg = colors.OnAccentSoft
					} else if setBtn.Hovered() || setBtn.Pressed() {
						setBtn.Background(colors.Surface2)
						setFg = colors.Text
					}
					setBtn.Children(func() {
						ui.Icon(c, iconSettings).FontSize(13).TextColor(setFg).Shrink(0)
						ui.Text(c, "设置").FontSize(11.5).TextColor(setFg).NoWrap()
					})
					if setBtn.Clicked() {
						if sb.BackendAvailable {
							openEntry(SystemAppSettingsID)
						} else {
							s.activeOverlay = OverlaySettings
							s.settingsSaved = ""
						}
					}
				})
		})
}

func (s *State) renderCatalogOpenGroup(c *ui.Context, colors palette, cat WorkbenchCatalogSnapshot, openEntry func(string), deferAction func(func())) {
	expanded := s.sidebar.IsCatalogGroupExpanded(catalogGroupOpen)
	ui.Column(c.Key("catalog-group-open")).FillWidth().Gap(3).Children(func() {
		ui.Row(c).FillWidth().PaddingX(4).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(4).Children(func() {
			toggle := ui.ButtonBase(c.Key("catalog-toggle-open")).
				Gap(4).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer).
				Label(fmt.Sprintf("已打开 (%d)", len(cat.OpenItems)))
			chev := iconChevronRight
			if expanded {
				chev = iconChevronDown
			}
			toggle.Children(func() {
				ui.Icon(c, chev).FontSize(12).TextColor(colors.Text3).Shrink(0)
				ui.Text(c, fmt.Sprintf("已打开 (%d)", len(cat.OpenItems))).
					FontSize(11).FontWeight(500).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
			})
			if toggle.Clicked() {
				s.sidebar.SetCatalogGroupExpanded(catalogGroupOpen, !expanded)
			}

			reclaimBtn := ui.ButtonBase(c.Key("catalog-reclaim-inactive")).
				Padding(2, 5).
				Radius(4).
				Label("回收非活跃").
				Tooltip("关闭无未保存草稿的非活跃视图，自动保留当前视图与含草稿视图").
				Cursor(ui.CursorPointer).
				Disabled(cat.ReclaimableCount == 0).
				Shrink(0)
			rcFg := colors.Text3
			if cat.ReclaimableCount == 0 {
				reclaimBtn.Opacity(0.5)
			} else if reclaimBtn.Hovered() {
				reclaimBtn.Background(colors.Surface2)
				rcFg = colors.Text
			}
			reclaimBtn.Children(func() {
				ui.Text(c, "回收非活跃").FontSize(11).TextColor(rcFg).NoWrap()
			})
			if reclaimBtn.Clicked() && cat.ReclaimableCount > 0 {
				deferAction(func() {
					s.sidebar.ReclaimInactiveApps()
				})
			}
		})

		if !expanded {
			return
		}
		for _, item := range cat.OpenItems {
			entry := item
			row := ui.Row(c.Key("cat-open-row-"+entry.AppID)).
				FillWidth().
				Padding(5, 8).
				Gap(6).
				Radius(WorkbenchRadiusDefault).
				AlignItems(ui.Center).
				Transition(uiColorTransition)
			rowHovered := row.Hovered()
			fg := colors.Text
			if entry.IsActive {
				row.Background(colors.AccentSoft)
				fg = colors.OnAccentSoft
			} else if rowHovered {
				row.Background(colors.Surface2)
			}
			row.Children(func() {
				mainBtn := ui.ButtonBase(c.Key("cat-open-sel-"+entry.AppID)).
					Grow(1).
					MinWidth(0).
					Gap(6).
					AlignItems(ui.Center).
					Label(entry.Title).
					Cursor(ui.CursorPointer)
				mainBtn.Children(func() {
					dotCol := trustDomainTokensForPalette(entry.TrustDomain, colors).Dot
					if entry.IsActive {
						dotCol = colors.Accent
					}
					ui.Box(c).Width(CatalogRowIndent).Height(16).Center().Shrink(0).Children(func() {
						uiDot(c, dotCol, 6)
					})
					t := ui.Text(c, entry.Title).FontSize(12).TextColor(fg).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
					if entry.IsActive {
						t.FontWeight(500)
					}
				})
				if mainBtn.Clicked() {
					openEntry(entry.AppID)
				}

				if entry.HasLocalDraft {
					ui.Box(c).Padding(1, 5).Radius(4).Background(colors.AccentSoft).Shrink(0).Children(func() {
						ui.Text(c, "草稿").FontSize(10.5).FontWeight(500).TextColor(colors.OnAccentSoft).NoWrap()
					})
				}

				// Show close '×' ONLY on active or hovered row (never cluttering dormant/inactive rows).
				if entry.IsActive || rowHovered {
					closeBtn := ui.ButtonBase(c.Key("cat-open-close-"+entry.AppID)).
						Size(20, 20).
						Radius(4).
						Center().
						Label("关闭 " + entry.Title).
						Tooltip("关闭 " + entry.Title + "（含未保存草稿时先确认）").
						Cursor(ui.CursorPointer).
						Shrink(0)
					xFg := colors.Text3
					if closeBtn.Hovered() {
						closeBtn.Background(colors.Surface)
						xFg = colors.Danger
					}
					closeBtn.Children(func() {
						ui.Icon(c, iconX).FontSize(11).TextColor(xFg)
					})
					if closeBtn.Clicked() {
						appID := entry.AppID
						controls := s.windowControls
						deferAction(func() {
							if closed, _ := s.sidebar.RequestCloseApp(appID); closed && controls != nil && controls.Resize != nil {
								if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
									controls.Resize(w, h)
								}
							}
						})
					}
				}
			})
		}
	})
}

func (s *State) renderCatalogPinnedGroup(c *ui.Context, colors palette, items []WorkbenchCatalogEntry, openEntry func(string)) {
	expanded := s.sidebar.IsCatalogGroupExpanded(catalogGroupPinned)
	ui.Column(c.Key("catalog-group-pinned")).FillWidth().Gap(3).Children(func() {
		toggle := ui.ButtonBase(c.Key("catalog-toggle-pinned")).
			FillWidth().
			PaddingX(4).
			Gap(4).
			AlignItems(ui.Center).
			Cursor(ui.CursorPointer).
			Label(fmt.Sprintf("已固定 · 休眠 (%d)", len(items)))
		chev := iconChevronRight
		if expanded {
			chev = iconChevronDown
		}
		toggle.Children(func() {
			ui.Icon(c, chev).FontSize(12).TextColor(colors.Text3).Shrink(0)
			ui.Text(c, fmt.Sprintf("已固定 · 休眠 (%d)", len(items))).
				FontSize(11).FontWeight(500).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
		})
		if toggle.Clicked() {
			s.sidebar.SetCatalogGroupExpanded(catalogGroupPinned, !expanded)
		}
		if !expanded {
			return
		}
		for _, item := range items {
			entry := item
			row := ui.ButtonBase(c.Key("cat-pin-"+entry.AppID)).
				FillWidth().
				Padding(5, 8).
				Gap(6).
				Radius(WorkbenchRadiusDefault).
				AlignItems(ui.Center).
				Label(entry.Title).
				Tooltip("点击唤醒已固定应用（休眠态零后台占用）").
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			if row.Hovered() {
				row.Background(colors.Surface2)
			}
			row.Children(func() {
				ui.Box(c).Width(CatalogRowIndent).Height(16).Center().Shrink(0).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Border(1, colors.Text3)
				})
				ui.Text(c, entry.Title).FontSize(12).TextColor(colors.Text2).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
				ui.Icon(c, iconPin).FontSize(11).TextColor(colors.Text3).Shrink(0)
			})
			if row.Clicked() {
				openEntry(entry.AppID)
			}
		}
	})
}

func catalogActiveShownInOpenGroup(openItems []WorkbenchCatalogEntry, openGroupExpanded bool, appID string) bool {
	if !openGroupExpanded || appID == "" {
		return false
	}
	for _, item := range openItems {
		if item.AppID == appID && item.IsActive {
			return true
		}
	}
	return false
}

func catalogCategoryRowHighlighted(entry WorkbenchCatalogEntry, activeShownInOpenGroup bool) bool {
	if !entry.IsActive {
		return false
	}
	return !activeShownInOpenGroup
}

func (s *State) renderCatalogCategoryGroup(c *ui.Context, colors palette, groupKey, heading string, items []WorkbenchCatalogEntry, openItems []WorkbenchCatalogEntry, searching bool, openEntry func(string)) {
	expanded := s.sidebar.IsCatalogGroupExpanded(groupKey)
	openGroupExpanded := s.sidebar.IsCatalogGroupExpanded(catalogGroupOpen)
	showAll := searching || groupKey == catalogGroupSystem || s.sidebar.isCatalogGroupShowAll(groupKey)

	ui.Column(c.Key("catalog-group-" + groupKey)).FillWidth().Gap(3).Children(func() {
		toggle := ui.ButtonBase(c.Key("catalog-toggle-" + groupKey)).
			FillWidth().
			PaddingX(4).
			Gap(4).
			AlignItems(ui.Center).
			Cursor(ui.CursorPointer).
			Label(fmt.Sprintf("%s (%d)", heading, len(items)))
		chev := iconChevronRight
		if expanded {
			chev = iconChevronDown
		}
		toggle.Children(func() {
			ui.Icon(c, chev).FontSize(12).TextColor(colors.Text3).Shrink(0)
			ui.Text(c, fmt.Sprintf("%s (%d)", heading, len(items))).
				FontSize(11).FontWeight(500).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
		})
		if toggle.Clicked() {
			s.sidebar.SetCatalogGroupExpanded(groupKey, !expanded)
		}
		if !expanded {
			return
		}
		visible := items
		hiddenCount := 0
		if !showAll && len(items) > catalogGroupPreviewLimit {
			visible = items[:catalogGroupPreviewLimit]
			hiddenCount = len(items) - catalogGroupPreviewLimit
		}
		for _, item := range visible {
			entry := item
			row := ui.ButtonBase(c.Key("cat-"+groupKey+"-"+entry.AppID)).
				FillWidth().
				Padding(5, 8).
				Gap(6).
				Radius(WorkbenchRadiusDefault).
				AlignItems(ui.Center).
				Label(entry.Title).
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			fg := colors.Text
			shownInOpen := catalogActiveShownInOpenGroup(openItems, openGroupExpanded, entry.AppID)
			if catalogCategoryRowHighlighted(entry, shownInOpen) {
				row.Background(colors.AccentSoft)
				fg = colors.OnAccentSoft
			} else {
				if entry.IsActive && shownInOpen {
					fg = colors.Text2
				}
				if row.Hovered() {
					row.Background(colors.Surface2)
				}
			}
			row.Children(func() {
				tok := trustDomainTokensForPalette(entry.TrustDomain, colors)
				ui.Box(c).Width(CatalogRowIndent).Height(16).Center().Shrink(0).Children(func() {
					switch entry.TrustDomain {
					case TrustDomainSystem:
						uiDot(c, tok.Dot, 6)
					case TrustDomainMCP:
						ui.Icon(c, iconCPU).FontSize(12).TextColor(tok.Foreground)
					default:
						ui.Icon(c, iconGlobe).FontSize(12).TextColor(tok.Foreground)
					}
				})
				ui.Text(c, entry.Title).FontSize(12).TextColor(fg).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
				badgeText := ""
				switch entry.TrustDomain {
				case TrustDomainMCP:
					badgeText = entry.ServerLabel
					if badgeText == "" {
						badgeText = "MCP"
					}
				case TrustDomainExternalSandbox:
					badgeText = "沙箱"
				}
				if badgeText != "" {
					ui.Box(c).Padding(1, 5).Radius(4).Background(colors.Surface2).Shrink(0).Children(func() {
						ui.Text(c, badgeText).FontSize(10).TextColor(colors.Text3).NoWrap()
					})
				}
			})
			if row.Clicked() {
				openEntry(entry.AppID)
			}
		}
		if hiddenCount > 0 {
			moreBtn := ui.ButtonBase(c.Key("cat-more-" + groupKey)).
				FillWidth().
				Padding(4, 8).
				Gap(6).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer).
				Label(fmt.Sprintf("展开其余 %d 项…", hiddenCount))
			moreBtn.Children(func() {
				ui.Box(c).Width(CatalogRowIndent).Shrink(0)
				ui.Text(c, fmt.Sprintf("展开其余 %d 项…", hiddenCount)).FontSize(11).TextColor(colors.Accent).NoWrap()
			})
			if moreBtn.Clicked() {
				s.sidebar.setCatalogGroupShowAll(groupKey, true)
			}
		}
	})
}

// renderCloseDraftConfirmModal renders the non-destructive confirmation dialog
// protecting unsaved LocalDraft when closing a side App view (README.md §2.3).
func (s *State) renderCloseDraftConfirmModal(c *ui.Context, colors palette, pending *PendingCloseConfirm, deferAction func(func())) {
	if pending == nil || s.sidebar == nil {
		return
	}
	scrim := ui.Box(c.Key("close-draft-scrim")).
		Absolute().
		Top(0).Right(0).Bottom(0).Left(0).
		Background(colors.Scrim).
		Center()
	if scrim.OverlayShortcut(0, ui.KeyEscape) {
		s.sidebar.CancelCloseConfirm()
		return
	}
	scrim.Children(func() {
		ui.Column(c.Key("close-draft-dialog")).
			Width(360).
			Padding(18).
			Gap(12).
			Radius(WorkbenchRadiusMD).
			Background(colors.Surface).
			Border(1, colors.LineStrong).
			Shadow(0, 12, 32, 0, colors.ShadowPop).
			Role(ui.RoleAlertDialog).
			Label("关闭前确认未保存草稿").
			Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconTriangleAlert).FontSize(18).TextColor(colors.Warning).Shrink(0)
					ui.Text(c, "视图存在未保存草稿").FontSize(14).FontWeight(600).TextColor(colors.Text)
				})
				ui.Text(c, fmt.Sprintf("「%s」包含尚未保存的本地草稿，关闭前请选择处理方式：", pending.Title)).
					FontSize(12.5).LineHeight(1.5).TextColor(colors.Text2)
				if pending.DraftPreview != "" {
					ui.Box(c).FillWidth().Padding(8, 10).Radius(WorkbenchRadiusDefault).Background(colors.Canvas).Border(1, colors.Line).Children(func() {
						ui.Text(c, pending.DraftPreview).Font(fontMono).FontSize(11.5).TextColor(colors.Text2).MaxLines(2).Ellipsis("…")
					})
				}
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					if uiButton(c, "draft-confirm-continue", "继续编辑", nil, btnPrimary, colors, false).FillWidth().Center().Clicked() {
						s.sidebar.CancelCloseConfirm()
					}
					if uiButton(c, "draft-confirm-cache", "保留草稿缓存并关闭视图", nil, btnQuiet, colors, false).FillWidth().Center().Clicked() {
						appID := pending.AppID
						controls := s.windowControls
						deferAction(func() {
							s.sidebar.ConfirmCloseKeepDraftCache(appID)
							if controls != nil && controls.Resize != nil {
								if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
									controls.Resize(w, h)
								}
							}
						})
					}
					discard := ui.ButtonBase(c.Key("draft-confirm-discard")).
						FillWidth().
						Height(32).
						Center().
						Radius(9).
						Background(colors.DangerSoft).
						Border(1, colors.Danger.Alpha(0.32)).
						Label("放弃未保存草稿并关闭").
						Cursor(ui.CursorPointer)
					discard.Children(func() {
						ui.Text(c, "放弃未保存草稿并关闭").FontSize(12.5).FontWeight(500).TextColor(colors.Danger).NoWrap()
					})
					if discard.Clicked() {
						appID := pending.AppID
						controls := s.windowControls
						deferAction(func() {
							s.sidebar.ConfirmCloseDiscardDraft(appID)
							if controls != nil && controls.Resize != nil {
								if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
									controls.Resize(w, h)
								}
							}
						})
					}
				})
			})
	})
}
