package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

// BackgroundForkItem is the sanitized UI projection of an active background
// fork segment or managed task rendered in the borderless fork strip above the
// main conversation composer (Issue #90 Stage C, Screens 01–04).
type BackgroundForkItem struct {
	ID           string
	TaskID       string
	BranchRef    string
	SegmentID    string
	Title        string
	HarnessLabel string
	StatusLabel  string
	ElapsedLabel string
	ProgressNote string
	WarningTone  bool
}

// SummaryCardTarget identifies a specific panel, view epoch, object, and
// optional range referenced by a chat summary card.
type SummaryCardTarget struct {
	ID          string
	AppID       string
	ViewID      string
	NavEpoch    uint64
	ObjectID    string
	RangeLabel  string
	Title       string
	Subtitle    string
	BadgeText   string
	TrustDomain WorkbenchTrustDomain
}

// SummaryCardSyncState is the strictly verified live sync status between a
// chat summary card and the right-hand active App panel (PR #91, README.md §3.3).
// It NEVER relies on SidebarSnapshot.ActiveAppID alone.
type SummaryCardSyncState struct {
	ExpandedInRightPane bool
	ShowLocateButton    bool
	StatusLabel         string
	LocateLabel         string
	FallbackOpenLabel   string
	MismatchReason      string
}

// VerifySummaryCardSync validates target against the full live SidebarSnapshot:
// ActivePanel (AppID, ViewID, NavEpoch, Status, ActiveObjectID), visibility,
// and ActivePanel.Selection / ActiveSelection (ViewID, NavEpoch, ObjectID,
// RangeLabel). Whenever the target panel is closed, hidden, degraded, switched
// to another object, navigated to a newer NavEpoch, or its selection range no
// longer matches, ShowLocateButton is strictly false.
func VerifySummaryCardSync(target SummaryCardTarget, sb SidebarSnapshot, wideLayout bool) SummaryCardSyncState {
	fallbackOpen := "在右侧打开"
	if !wideLayout {
		fallbackOpen = "在侧边打开"
	}
	if sb.ActivePanel == nil || sb.ActivePanel.Status == ViewStatusClosed {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "panel_closed",
		}
	}
	if sb.ActivePanel.Status == ViewStatusDegraded {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "panel_degraded",
		}
	}
	if !wideLayout && !sb.NarrowShowingSide {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "panel_not_visible",
		}
	}

	panel := sb.ActivePanel
	if strings.TrimSpace(panel.ViewID) == "" || panel.NavEpoch == 0 {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "panel_uninitialized",
		}
	}
	if strings.TrimSpace(target.AppID) == "" || panel.AppID != strings.TrimSpace(target.AppID) {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "app_mismatch",
		}
	}
	wantViewID := strings.TrimSpace(target.ViewID)
	wantObj := strings.TrimSpace(target.ObjectID)
	if wantViewID == "" && wantObj == "" {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "target_identity_insufficient",
		}
	}
	if wantViewID != "" && panel.ViewID != wantViewID {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "view_id_mismatch",
		}
	}
	if target.NavEpoch == 0 {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "nav_epoch_missing",
		}
	}
	if panel.NavEpoch != target.NavEpoch {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "nav_epoch_stale",
		}
	}
	if wantObj != "" && strings.TrimSpace(panel.ActiveObjectID) != wantObj {
		return SummaryCardSyncState{
			FallbackOpenLabel: fallbackOpen,
			MismatchReason:    "object_mismatch",
		}
	}

	statusLabel := "已在右侧展开"
	if !wideLayout {
		statusLabel = "已在侧边展开"
	}
	out := SummaryCardSyncState{
		ExpandedInRightPane: true,
		StatusLabel:         statusLabel,
	}

	// Verify active selection snapshot before exposing "定位到 ...".
	sel := panel.Selection
	if sel == nil && sb.ActiveSelection != nil && sb.ActiveSelection.ViewID == panel.ViewID {
		sel = sb.ActiveSelection
	}
	if sel == nil {
		out.MismatchReason = "selection_missing"
		return out
	}
	if sel.ViewID != panel.ViewID || sel.NavEpoch != panel.NavEpoch {
		out.MismatchReason = "selection_epoch_stale"
		return out
	}
	if wantObj := strings.TrimSpace(target.ObjectID); wantObj != "" && strings.TrimSpace(sel.ObjectID) != wantObj {
		out.MismatchReason = "selection_object_mismatch"
		return out
	}
	wantRange := strings.TrimSpace(target.RangeLabel)
	gotRange := strings.TrimSpace(sel.RangeLabel)
	if wantRange != "" && gotRange != wantRange {
		out.MismatchReason = "range_mismatch"
		return out
	}

	locateTarget := gotRange
	if locateTarget == "" {
		locateTarget = wantRange
	}
	if locateTarget == "" {
		locateTarget = strings.TrimSpace(sel.ObjectID)
	}
	if locateTarget == "" {
		out.MismatchReason = "range_missing"
		return out
	}
	out.ShowLocateButton = true
	out.LocateLabel = "定位到 " + truncateRunes(locateTarget, 22)
	return out
}

// BuildBackgroundForkItems derives active background fork strip entries from
// real Core branch refs and managed tasks without fabricating progress metrics.
func BuildBackgroundForkItems(branches []model.BranchRefState, tasks []model.ManagedTask, activeBranchRef string, now time.Time) []BackgroundForkItem {
	taskByID := make(map[string]model.ManagedTask, len(tasks))
	for _, t := range tasks {
		if id := strings.TrimSpace(t.ID); id != "" {
			taskByID[id] = t
		}
	}

	seenTask := make(map[string]bool)
	seenBranch := make(map[string]bool)
	var out []BackgroundForkItem

	formatElapsed := func(since time.Time) string {
		if since.IsZero() || now.IsZero() || now.Before(since) {
			return ""
		}
		d := now.Sub(since)
		if d < time.Minute {
			secs := int(d.Seconds())
			if secs < 1 {
				secs = 1
			}
			return fmt.Sprintf("%ds", secs)
		}
		mins := int(d.Minutes())
		if mins < 60 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dh%dm", mins/60, mins%60)
	}

	isActiveTaskStatus := func(t model.ManagedTask) bool {
		if t.Cancelling {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(t.Status)) {
		case "running", "in_progress", "queued", "pending", "waiting_judge", "needs_verification":
			return true
		default:
			return false
		}
	}

	humanTaskStatus := func(t model.ManagedTask) (string, bool) {
		if t.Cancelling {
			return "正在请求取消", true
		}
		switch strings.ToLower(strings.TrimSpace(t.Status)) {
		case "running", "in_progress":
			return "运行中", false
		case "queued", "pending":
			return "排队中", false
		case "waiting_judge", "needs_verification":
			return "待核对", true
		default:
			return "后台运行中", false
		}
	}

	// 1. Live non-archived task/background branch refs from Core.
	for _, b := range branches {
		if b.Archived {
			continue
		}
		ref := strings.TrimSpace(b.Ref)
		isFork := b.Role == model.SegmentRoleTask ||
			b.Role == model.SegmentRoleBranch ||
			len(b.BackgroundSegments) > 0 ||
			(ref != "" && ref != "main" && ref != "dream" && ref != strings.TrimSpace(activeBranchRef))
		if !isFork {
			continue
		}
		if ref != "" && seenBranch[ref] {
			continue
		}
		if ref != "" {
			seenBranch[ref] = true
		}

		item := BackgroundForkItem{
			ID:          ref,
			TaskID:      strings.TrimSpace(b.TaskID),
			BranchRef:   ref,
			SegmentID:   strings.TrimSpace(b.HeadSegmentID),
			Title:       ref,
			StatusLabel: "运行中",
		}
		if (item.SegmentID == "" || ref == "main") && len(b.BackgroundSegments) > 0 {
			item.SegmentID = strings.TrimSpace(b.BackgroundSegments[0])
		}
		if item.ID == "" {
			item.ID = item.SegmentID
		}
		if t, ok := taskByID[item.TaskID]; ok {
			seenTask[t.ID] = true
			if strings.TrimSpace(t.Title) != "" {
				item.Title = strings.TrimSpace(t.Title)
			}
			if t.Harness != "" {
				item.HarnessLabel = compactAgentName(string(t.Harness))
			}
			item.StatusLabel, item.WarningTone = humanTaskStatus(t)
			startTS := t.CreatedAt
			if startTS.IsZero() {
				startTS = t.UpdatedAt
			}
			item.ElapsedLabel = formatElapsed(startTS)
			item.ProgressNote = strings.TrimSpace(t.ProgressNote)
		} else {
			item.ElapsedLabel = formatElapsed(b.UpdatedAt)
		}
		if item.Title == "" {
			item.Title = item.SegmentID
		}
		if item.Title != "" {
			out = append(out, item)
		}
	}

	// 2. Active managed tasks that do not yet have a separate BranchRefState row.
	for _, t := range tasks {
		id := strings.TrimSpace(t.ID)
		if id == "" || seenTask[id] || !isActiveTaskStatus(t) {
			continue
		}
		seenTask[id] = true
		statusLbl, warnTone := humanTaskStatus(t)
		startTS := t.CreatedAt
		if startTS.IsZero() {
			startTS = t.UpdatedAt
		}
		title := strings.TrimSpace(t.Title)
		if title == "" {
			title = id
		}
		out = append(out, BackgroundForkItem{
			ID:           id,
			TaskID:       id,
			BranchRef:    strings.TrimSpace(t.BranchRef),
			SegmentID:    strings.TrimSpace(t.SegmentID),
			Title:        title,
			HarnessLabel: compactAgentName(string(t.Harness)),
			StatusLabel:  statusLbl,
			ElapsedLabel: formatElapsed(startTS),
			ProgressNote: strings.TrimSpace(t.ProgressNote),
			WarningTone:  warnTone,
		})
	}
	return out
}

// SetSummaryCards sets live-synced summary cards rendered in the main
// conversation stream (e.g. PR review, task diff, or sandbox document cards).
func (s *State) SetSummaryCards(cards []SummaryCardTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(cards) == 0 {
		s.summaryCards = nil
		return
	}
	s.summaryCards = append([]SummaryCardTarget(nil), cards...)
}

// SteeringForkTarget returns the currently selected background fork ID for
// non-destructive steering in the composer.
func (s *State) SteeringForkTarget() (id, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steeringForkID, s.steeringForkTitle
}

// ClearSteeringFork clears the composer steering target chip.
func (s *State) ClearSteeringFork() {
	s.mu.Lock()
	s.steeringTarget = BackgroundForkItem{}
	s.steeringForkID = ""
	s.steeringForkTitle = ""
	s.mu.Unlock()
}

// isModelUnavailableLocked reports whether Core is alive while no usable
// inference model/agent is currently available (D97 / Screen 08).
func (s *State) isModelUnavailableLocked() bool {
	if s.coreOffline {
		return false
	}
	if s.status.AgentConnected {
		return false
	}
	if strings.TrimSpace(s.status.WaitingReason) != "" {
		return true
	}
	return !s.activeAgentInstalledLocked()
}

// renderOfflineResilienceBanner renders the calm warm-amber offline Life Loop
// banner (D97 / Screen 08) without panic red error chrome.
func (s *State) renderOfflineResilienceBanner(c *ui.Context, colors palette, sb SidebarSnapshot, deferAction func(func())) {
	if !s.isModelUnavailableLocked() {
		return
	}
	msg := "Core 运行中 · 暂无可用模型 — 免模型提醒与确定性反射照常运行，留言将安全落盘排队。"
	if reason := strings.TrimSpace(s.status.WaitingReason); reason != "" {
		msg = fmt.Sprintf("Core 运行中 · 暂无可用模型（%s）— 提醒、反射与留言落盘均照常运行。", reason)
	}
	ui.Box(c).FillWidth().Padding(8, WorkbenchSpaceLG, 0, WorkbenchSpaceLG).Shrink(0).Children(func() {
		ui.Column(c.Key("offline-lifeloop-wrap")).FillWidth().Gap(6).Children(func() {
			uiOfflineStatusBanner(c, "offline-lifeloop-banner", msg, "免模型守护中", colors)
			ui.Row(c).FillWidth().Justify(ui.End).Gap(6).Children(func() {
				if uiChipButton(c, "offline-open-settings", "打开设置恢复底座", false, colors).Clicked() {
					if sb.BackendAvailable && s.sidebar != nil {
						controls := s.windowControls
						sidebar := s.sidebar
						deferAction(func() {
							if controls != nil && controls.Size != nil && controls.Resize != nil {
								curW, curH := controls.Size()
								if newW, newH, ok := sidebar.PlanWindowExpand(curW, curH); ok {
									controls.Resize(newW, newH)
								}
							}
							_, _ = s.OpenSystemApp(SystemAppSettingsID)
						})
					} else {
						s.activeOverlay = OverlaySettings
						s.settingsSaved = ""
					}
				}
			})
		})
	})
}

// renderBackgroundForkStrip renders the borderless inset background fork task
// strip above the composer with "插话引导" and "进度" actions (Issue #90 Stage C).
func (s *State) renderBackgroundForkStrip(c *ui.Context, colors palette, sb SidebarSnapshot, deferAction func(func())) {
	items := BuildBackgroundForkItems(s.branches, s.tasks, s.activeBranchRef, s.now())
	if len(items) == 0 {
		return
	}
	top := items[0]
	dotCol := colors.Accent
	if top.WarningTone {
		dotCol = colors.Warning
	}
	var metaParts []string
	if top.HarnessLabel != "" {
		metaParts = append(metaParts, top.HarnessLabel)
	}
	statusPart := top.StatusLabel
	if top.ElapsedLabel != "" {
		statusPart += " " + top.ElapsedLabel
	}
	if statusPart != "" {
		metaParts = append(metaParts, statusPart)
	}
	if len(items) > 1 {
		metaParts = append(metaParts, fmt.Sprintf("另有 %d 项后台分叉", len(items)-1))
	}
	metaLine := strings.Join(metaParts, " · ")

	ui.Row(c.Key("bg-fork-strip")).
		FillWidth().
		Padding(WorkbenchSpaceSM, WorkbenchSpaceMD).
		Gap(WorkbenchSpaceSM).
		Radius(WorkbenchRadiusMD).
		Background(colors.Surface2).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Shrink(0).
		Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).Gap(WorkbenchSpaceSM).AlignItems(ui.Center).Children(func() {
				uiDot(c, dotCol, 7)
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, "后台分叉 · "+top.Title).
						FontSize(12).FontWeight(500).TextColor(colors.Text).MaxLines(1).Ellipsis("…")
					if metaLine != "" {
						ui.Text(c, metaLine).
							FontSize(11).TextColor(colors.Text3).FontFeatures("tnum").MaxLines(1).Ellipsis("…")
					}
				})
			})

			ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
				if uiChipButton(c, "fork-strip-progress", "进度", true, colors).Clicked() {
					taskID := top.TaskID
					if s.sidebar != nil {
						controls := s.windowControls
						sidebar := s.sidebar
						deferAction(func() {
							if controls != nil && controls.Size != nil && controls.Resize != nil {
								curW, curH := controls.Size()
								if newW, newH, ok := sidebar.PlanWindowExpand(curW, curH); ok {
									controls.Resize(newW, newH)
								}
							}
							_, _ = s.OpenSystemApp(SystemAppBoardID)
							if taskID != "" {
								_ = sidebar.SetPanelObject(SystemAppBoardID, taskID)
							}
						})
					}
				}
				if uiChipButton(c, "fork-strip-steer", "插话引导", false, colors).Clicked() {
					s.steeringTarget = top
					s.steeringForkID = top.ID
					s.steeringForkTitle = top.Title
					s.restoreComposerFocus = true
				}
			})
		})
}

// renderWorkbenchSelectionChip renders the docked composer selection reference
// chip matching the right-pane locked selection (3px rose/sakura-plum left bar
// + "已引用" badge, DESIGN.md / Screens 01–03).
func (s *State) renderWorkbenchSelectionChip(c *ui.Context, colors palette, sb SidebarSnapshot) {
	ref := sb.PendingDraftQuote
	isDraftQuote := ref != nil
	if ref == nil {
		ref = sb.ActiveSelection
	}
	if ref == nil {
		return
	}

	var parts []string
	if lbl := strings.TrimSpace(ref.SourceLabel); lbl != "" {
		parts = append(parts, lbl)
	}
	if obj := strings.TrimSpace(ref.ObjectID); obj != "" {
		parts = append(parts, obj)
	}
	if rng := strings.TrimSpace(ref.RangeLabel); rng != "" && rng != strings.TrimSpace(ref.ObjectID) {
		parts = append(parts, rng)
	}
	refSummary := "引用自 " + strings.Join(parts, " · ")

	uiSelectionAccentRow(c, "side-selection-bar", colors, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
				if isDraftQuote {
					uiSelectionReferencedBadge(c, ref.RangeLabel, colors)
				}
				ui.Text(c, refSummary).
					FontSize(11.5).FontWeight(500).TextColor(colors.OnAccentSoft).
					MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
			})

			ui.Row(c).AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
				if !isDraftQuote {
					if uiButton(c, "sel-attach-draft", "引用选区", nil, btnGhost, colors, false).Clicked() && s.sidebar != nil {
						s.sidebar.AttachActiveSelectionToDraft()
					}
				}
				if uiIconButton(c, "sel-dismiss", "移除选区引用", iconX, iconBtnSmall, colors, false).Clicked() && s.sidebar != nil {
					if isDraftQuote {
						s.sidebar.ClearPendingDraftQuote()
					} else {
						s.sidebar.DismissActiveSelection()
					}
				}
			})
		})
	})
}

// renderSteeringTargetChip displays the active background-fork steering target
// above the composer input when the user clicks "插话引导".
func (s *State) renderSteeringTargetChip(c *ui.Context, colors palette) {
	if strings.TrimSpace(s.steeringForkID) == "" {
		return
	}
	label := "插话引导 · " + s.steeringForkTitle
	if strings.TrimSpace(s.steeringForkTitle) == "" {
		label = "插话引导 · " + s.steeringForkID
	}
	uiSelectionAccentRow(c, "steering-fork-chip", colors, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
			ui.Text(c, label).FontSize(11.5).FontWeight(500).TextColor(colors.OnAccentSoft).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
			if uiIconButton(c, "steering-fork-clear", "取消插话引导", iconX, iconBtnSmall, colors, false).Clicked() {
				s.steeringTarget = BackgroundForkItem{}
				s.steeringForkID = ""
				s.steeringForkTitle = ""
			}
		})
	})
}

// renderStreamSummaryCards renders any live-synced summary cards inside the
// chat stream, strictly verified via VerifySummaryCardSync.
func (s *State) renderStreamSummaryCards(c *ui.Context, colors palette, sb SidebarSnapshot, wideLayout bool, deferAction func(func())) {
	if len(s.summaryCards) == 0 {
		return
	}
	for i, card := range s.summaryCards {
		target := card
		syncState := VerifySummaryCardSync(target, sb, wideLayout)
		key := target.ID
		if key == "" {
			key = fmt.Sprintf("summary-card-%d", i)
		}
		renderWorkbenchSummaryCard(c, key, target, syncState, colors, func() {
			if s.sidebar != nil {
				appID := target.AppID
				objID := target.ObjectID
				deferAction(func() {
					if !s.sidebar.ShowSidePane() && appID != "" {
						if _, isSys := LookupSystemAppSpec(appID); isSys {
							_, _ = s.OpenSystemApp(appID)
						} else {
							_, _ = s.OpenSideApp(appID)
						}
					}
					if objID != "" && appID != "" {
						_ = s.sidebar.SetPanelObject(appID, objID)
					}
				})
			}
		}, func() {
			if s.sidebar != nil && target.AppID != "" {
				appID := target.AppID
				objID := target.ObjectID
				controls := s.windowControls
				deferAction(func() {
					if controls != nil && controls.Size != nil && controls.Resize != nil {
						curW, curH := controls.Size()
						if newW, newH, ok := s.sidebar.PlanWindowExpand(curW, curH); ok {
							controls.Resize(newW, newH)
						}
					}
					if _, isSys := LookupSystemAppSpec(appID); isSys {
						_, _ = s.OpenSystemApp(appID)
					} else {
						_, _ = s.OpenSideApp(appID)
					}
					if objID != "" {
						_ = s.sidebar.SetPanelObject(appID, objID)
					}
				})
			}
		})
	}
}

func renderWorkbenchSummaryCard(
	c *ui.Context,
	key string,
	target SummaryCardTarget,
	syncState SummaryCardSyncState,
	colors palette,
	onLocate func(),
	onOpen func(),
) {
	trustTok := trustDomainTokensForPalette(target.TrustDomain, colors)
	ui.Column(c.Key("wb-summary-"+key)).
		FillWidth().
		Padding(WorkbenchSpaceMD).
		Gap(WorkbenchSpaceSM).
		Radius(WorkbenchRadiusMD).
		Background(colors.Surface).
		Border(1, colors.Line).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(WorkbenchSpaceSM).Children(func() {
				ui.Text(c, target.Title).FontSize(13).FontWeight(600).TextColor(colors.Text).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
				if badge := strings.TrimSpace(target.BadgeText); badge != "" {
					ui.Box(c).Padding(2, WorkbenchSpaceSM).Radius(WorkbenchRadiusFull).Background(colors.SuccessSoft).Shrink(0).Children(func() {
						ui.Text(c, badge).FontSize(11).FontWeight(500).TextColor(colors.Success).NoWrap()
					})
				}
			})

			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(WorkbenchSpaceSM).Children(func() {
				sub := strings.TrimSpace(target.Subtitle)
				if sub == "" {
					sub = strings.TrimSpace(target.ObjectID)
				}
				if sub != "" {
					ui.Text(c, sub).Font(fontMono).FontSize(11.5).TextColor(colors.Text3).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
				}
				ui.Text(c, trustTok.Label).FontSize(11).TextColor(colors.Text2).NoWrap().Shrink(0)
			})

			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(WorkbenchSpaceSM).Children(func() {
				if syncState.ShowLocateButton && syncState.LocateLabel != "" {
					if uiChipButton(c, "wb-summary-locate-"+key, syncState.LocateLabel, false, colors).Clicked() && onLocate != nil {
						onLocate()
					}
				} else if !syncState.ExpandedInRightPane && syncState.FallbackOpenLabel != "" {
					if uiChipButton(c, "wb-summary-open-"+key, syncState.FallbackOpenLabel, false, colors).Clicked() && onOpen != nil {
						onOpen()
					}
				} else {
					ui.Spacer(c)
				}

				if syncState.ExpandedInRightPane && syncState.StatusLabel != "" {
					ui.Row(c).
						Padding(2, WorkbenchSpaceSM).
						Gap(4).
						AlignItems(ui.Center).
						Radius(WorkbenchRadiusFull).
						Background(colors.AccentSoft).
						Shrink(0).
						Children(func() {
							ui.Icon(c, iconCheck).FontSize(12).TextColor(colors.OnAccentSoft).Shrink(0)
							ui.Text(c, syncState.StatusLabel).FontSize(11).FontWeight(500).TextColor(colors.OnAccentSoft).NoWrap()
						})
				}
			})
		})
}
