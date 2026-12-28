package ui

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

const (
	streamDisclosureKey = "__stream__"
	welcomeGapThreshold = 15 * time.Minute
	welcomeRotateGap    = 60 * time.Minute
)

func isTerminalToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done", "failed", "error", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func isFailedToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "error":
		return true
	default:
		return false
	}
}

type toolShape int

const (
	toolShapeDot toolShape = iota
	toolShapeEdit
	toolShapeRead
)

func toolShapeKind(kind, title string) toolShape {
	combined := strings.ToLower(strings.TrimSpace(kind + " " + title))
	switch {
	case strings.Contains(combined, "edit") || strings.Contains(combined, "write") || strings.Contains(combined, "patch") || strings.Contains(combined, "delete") || strings.Contains(combined, "写入") || strings.Contains(combined, "修改") || strings.Contains(combined, "保存"):
		return toolShapeEdit
	case strings.Contains(combined, "read") || strings.Contains(combined, "search") || strings.Contains(combined, "fetch") || strings.Contains(combined, "grep") || strings.Contains(combined, "glob") || strings.Contains(combined, "读取") || strings.Contains(combined, "查找") || strings.Contains(combined, "查看"):
		return toolShapeRead
	default:
		return toolShapeDot
	}
}

func formatToolDuration(start, end time.Time) string {
	if start.IsZero() || end.IsZero() {
		return ""
	}
	d := end.Sub(start)
	if d < 0 {
		return ""
	}
	if d < 100*time.Millisecond {
		ms := d.Milliseconds()
		if ms <= 0 {
			return "0.1s"
		}
		return fmt.Sprintf("%dms", ms)
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d.Minutes())
	secs := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm%02ds", mins, secs)
}

func looksLikeRawIdentifier(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || containsCJK(trimmed) {
		return false
	}
	return strings.Contains(trimmed, "_") && !strings.Contains(trimmed, " ")
}

func trimSingleLine(s string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if cleaned == "" || maxRunes <= 0 {
		return cleaned
	}
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatToolStepDisplay(step model.ToolStep) (title, subtitle string) {
	rawTitle := strings.TrimSpace(step.Title)
	switch {
	case rawTitle == "":
		title = strings.TrimSuffix(humanizeToolActivity(step.Title, step.Kind), "…")
	case looksLikeRawIdentifier(rawTitle):
		title = strings.TrimSuffix(humanizeToolActivity(rawTitle, step.Kind), "…")
	default:
		title = rawTitle
	}
	if strings.TrimSpace(title) == "" {
		title = "执行操作"
	}

	rawIn := strings.TrimSpace(step.Input)
	if rawIn != "" && !looksLikeRawIdentifier(rawIn) {
		subtitle = trimSingleLine(rawIn, 42)
	}
	return title, subtitle
}

func formatToolDetail(step model.ToolStep) string {
	in := strings.TrimSpace(step.Input)
	out := strings.TrimSpace(step.Output)
	switch {
	case in != "" && out != "":
		// Skip repeating a short single-line input already displayed as the row subtitle.
		if !strings.Contains(in, "\n") && utf8.RuneCountInString(in) <= 42 {
			return out
		}
		return out + "\n\n输入: " + in
	case out != "":
		return out
	default:
		return in
	}
}

func humanizeRotationReason(reason, fallbackText string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "max_tokens":
		return "上下文已满"
	case "max_turns":
		return "达到轮次上限"
	case "idle", "idle_timeout":
		return "长时静默"
	case "day_rollover":
		return "新的一天"
	case "harness_switched":
		return "切换引擎"
	case "model_switched":
		return "切换模型"
	case "memory_updated", "dream_updated":
		return "记忆已更新"
	case "manual_from_settings", "manual_rotate", "manual", "welcome_back":
		return "手动换段"
	case "":
		if t := strings.TrimSpace(fallbackText); t != "" {
			return t
		}
		return "开启新段"
	default:
		if t := strings.TrimSpace(fallbackText); t != "" {
			return t
		}
		return strings.TrimSpace(reason)
	}
}

func formatAwayDuration(gap time.Duration) string {
	if gap < time.Minute {
		return "不到 1 分钟"
	}
	totalMins := int(gap.Minutes())
	if totalMins < 60 {
		return fmt.Sprintf("%d 分钟", totalMins)
	}
	hours := totalMins / 60
	mins := totalMins % 60
	if hours < 24 {
		if mins == 0 {
			return fmt.Sprintf("%d 小时", hours)
		}
		return fmt.Sprintf("%d 小时 %d 分", hours, mins)
	}
	days := hours / 24
	remHours := hours % 24
	if remHours == 0 {
		return fmt.Sprintf("%d 天", days)
	}
	return fmt.Sprintf("%d 天 %d 小时", days, remHours)
}

func (s *State) streamingThoughtInProgressLocked() bool {
	return s.StreamingText == "" && len(s.StreamingTools) == 0 && len(s.StreamingPlan) == 0
}

func (s *State) streamingThoughtSecondsLocked() int {
	if s.StreamingThoughtStartedAt.IsZero() {
		return 0
	}
	end := s.StreamingThoughtEndedAt
	if s.streamingThoughtInProgressLocked() {
		now := s.now()
		if now.After(end) {
			end = now
		}
	}
	dur := end.Sub(s.StreamingThoughtStartedAt)
	if dur < time.Second {
		return 1
	}
	return int(math.Round(dur.Seconds()))
}

// --- Thinking disclosure block ---

func (s *State) renderThinkingBlock(c *ui.Context, key, thought string, seconds int, inProgress bool, colors palette) {
	trimmed := strings.TrimSpace(thought)
	if !s.config.ShowThought || trimmed == "" {
		return
	}
	expanded := s.expandedThoughts[key]

	label := "思考过程"
	switch {
	case inProgress && seconds <= 0:
		label = "思考中…"
	case inProgress && seconds > 0:
		label = fmt.Sprintf("思考中 · %d 秒", seconds)
	case seconds > 0:
		label = fmt.Sprintf("思考了 %d 秒", seconds)
	}

	chev := iconChevronRight
	if expanded {
		chev = iconChevronDown
	}

	ui.Column(c.Key("thought-wrap-" + key)).FillWidth().AlignItems(ui.Start).Gap(0).Children(func() {
		btn := ui.ButtonBase(c.Key("thought-toggle-"+key)).
			AlignItems(ui.Center).
			Justify(ui.Start).
			Gap(6).
			Padding(2, 0).
			Label(label).
			Cursor(ui.CursorPointer).
			Transition(uiColorTransition)
		fg := colors.Text3
		if btn.Hovered() || btn.Pressed() {
			fg = colors.Text2
		}
		btn.Children(func() {
			ui.Icon(c, chev).FontSize(14).TextColor(fg).Shrink(0)
			ui.Text(c, label).FontSize(12).TextColor(fg).FontFeatures("tnum").NoWrap()
		})
		if btn.Clicked() {
			s.chatList.HoldPlace()
			if s.expandedThoughts == nil {
				s.expandedThoughts = make(map[string]bool)
			}
			s.expandedThoughts[key] = !expanded
		}

		if expanded {
			ui.Box(c.Key("thought-body-"+key)).
				FillWidth().
				Margin(6, 0, 0, 0).
				Padding(2, 0, 2, 12).
				BorderWidth(0, 0, 0, 2).
				BorderColor(colors.LineStrong).
				Children(func() {
					ui.Text(c, trimmed).
						FontSize(12.5).
						LineHeight(1.6).
						TextColor(colors.Text2).
						Selectable()
				})
		}
	})
}

// --- Live ACP Plan card ---

func (s *State) renderPlanCard(c *ui.Context, entries []model.PlanEntry, colors palette) {
	if len(entries) == 0 {
		return
	}
	doneCount := 0
	for _, e := range entries {
		if strings.EqualFold(strings.TrimSpace(e.Status), "completed") {
			doneCount++
		}
	}

	ui.Column(c.Key("live-plan-card")).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(12).
		Clip().
		Children(func() {
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Padding(9, 12).
				Gap(8).
				BorderWidth(0, 0, 1, 0).
				BorderColor(colors.Line).
				Children(func() {
					ui.Text(c, "计划").FontSize(12.5).FontWeight(600).TextColor(colors.Text).Grow(1).NoWrap()
					ui.Text(c, fmt.Sprintf("%d / %d", doneCount, len(entries))).
						FontSize(11.5).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						NoWrap()
				})

			ui.Column(c).FillWidth().Padding(12).Gap(0).Children(func() {
				for i, entry := range entries {
					isLast := i == len(entries)-1
					status := strings.ToLower(strings.TrimSpace(entry.Status))
					isDone := status == "completed"
					isActive := status == "in_progress"

					padBottom := float32(10)
					if isLast {
						padBottom = 0
					}

					ui.Row(c.Key(fmt.Sprintf("plan-step-%d", i))).
						FillWidth().
						AlignItems(ui.Stretch).
						Gap(8).
						Children(func() {
							// 18px step dot + vertical connector rail
							ui.Box(c).Width(18).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
								cx := r.X + 9
								cy := r.Y + 9
								if !isLast {
									p.Fill(ui.Rect{X: cx - 0.5, Y: r.Y + 18, W: 1, H: max(0, r.H-18)}, colors.LineStrong, 0)
								}
								dotRect := ui.Rect{X: r.X, Y: r.Y, W: 18, H: 18}
								switch {
								case isDone:
									p.Fill(dotRect, colors.Success, 9)
									p.Icon(iconCheck, ui.Rect{X: cx - 5.5, Y: cy - 5.5, W: 11, H: 11}, ui.Hex("#ffffff"))
								case isActive:
									p.Fill(dotRect, colors.Surface, 9)
									p.Stroke(dotRect, colors.Accent, 9, 1.5)
									p.Fill(ui.Rect{X: cx - 3, Y: cy - 3, W: 6, H: 6}, colors.Accent, 3)
								default:
									p.Fill(dotRect, colors.Surface, 9)
									p.Stroke(dotRect, colors.LineStrong, 9, 1.5)
								}
							})

							labelCol := colors.Text
							if !isDone && !isActive {
								labelCol = colors.Text3
							}
							ui.Box(c).Grow(1).MinWidth(0).Padding(0, 0, padBottom, 0).Children(func() {
								ui.Text(c, entry.Content).
									FontSize(12.5).
									LineHeight(1.45).
									TextColor(labelCol)
							})
						})
				}
			})
		})
}

// --- Collapsible Tool Activity card (live & persisted receipt) ---

func (s *State) isToolListExpandedLocked(key string, defaultOpen bool) bool {
	if s.expandedToolLists != nil {
		if open, ok := s.expandedToolLists[key]; ok {
			return open
		}
	}
	return defaultOpen
}

func (s *State) renderToolActivityCard(c *ui.Context, key string, tools []model.ToolStep, fallbackSummary string, live bool, colors palette) {
	fallback := strings.TrimSpace(fallbackSummary)
	if len(tools) == 0 && fallback == "" {
		return
	}

	expanded := s.isToolListExpandedLocked(key, live)
	runningCount := 0
	failedCount := 0
	for _, st := range tools {
		if isFailedToolStatus(st.Status) {
			failedCount++
		} else if !isTerminalToolStatus(st.Status) {
			runningCount++
		}
	}

	headIcon := iconCheck
	headIconCol := colors.Success
	headTitle := ""
	metaText := ""

	switch {
	case len(tools) == 0:
		headTitle = "办妥 1 件事"
		metaText = trimSingleLine(fallback, 28)
	case live || runningCount > 0:
		headIcon = iconGitCommit
		headIconCol = colors.Text2
		headTitle = fmt.Sprintf("%d 次工具", len(tools))
		var parts []string
		if runningCount > 0 {
			parts = append(parts, fmt.Sprintf("%d 运行中", runningCount))
		}
		if failedCount > 0 {
			parts = append(parts, fmt.Sprintf("%d 失败", failedCount))
		}
		metaText = strings.Join(parts, " · ")
	case failedCount > 0:
		headIcon = iconCircleAlert
		headIconCol = colors.Danger
		headTitle = fmt.Sprintf("%d 次工具", len(tools))
		metaText = fmt.Sprintf("%d 失败", failedCount)
	default:
		headIcon = iconCheck
		headIconCol = colors.Success
		headTitle = fmt.Sprintf("办妥 %d 件事", len(tools))
		if !expanded && len(tools) == 1 {
			t, sub := formatToolStepDisplay(tools[0])
			if sub != "" {
				metaText = sub
			} else {
				metaText = t
			}
		} else if !expanded && fallback != "" {
			metaText = trimSingleLine(fallback, 28)
		}
	}

	chev := iconChevronDown
	if expanded {
		chev = iconChevronUp
	}

	ui.Column(c.Key("acts-card-"+key)).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(10).
		Clip().
		Children(func() {
			head := ui.ButtonBase(c.Key("acts-head-"+key)).
				FillWidth().
				Padding(7, 10).
				Gap(8).
				AlignItems(ui.Center).
				Label(headTitle).
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			if head.Hovered() || head.Pressed() {
				head.Background(colors.Hover)
			}
			head.Children(func() {
				ui.Icon(c, headIcon).FontSize(14).TextColor(headIconCol).Shrink(0)
				ui.Text(c, headTitle).FontSize(12).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
				ui.Spacer(c)
				if metaText != "" {
					ui.Text(c, metaText).
						FontSize(11.5).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						MaxLines(1).
						Ellipsis("…").
						Shrink(1).
						MinWidth(0)
				}
				ui.Icon(c, chev).FontSize(14).TextColor(colors.Text3).Shrink(0)
			})
			if head.Clicked() {
				s.chatList.HoldPlace()
				if s.expandedToolLists == nil {
					s.expandedToolLists = make(map[string]bool)
				}
				s.expandedToolLists[key] = !expanded
			}

			if expanded {
				ui.Column(c.Key("acts-list-"+key)).
					FillWidth().
					BorderWidth(1, 0, 0, 0).
					BorderColor(colors.Line).
					Padding(4, 0).
					Children(func() {
						if len(tools) == 0 {
							ui.Box(c).FillWidth().Padding(4, 10).Children(func() {
								ui.Text(c, fallback).FontSize(12).TextColor(colors.Text2).Selectable()
							})
							return
						}

						for i, step := range tools {
							stepKey := step.ID
							if stepKey == "" {
								stepKey = fmt.Sprintf("step-%d", i)
							}
							rowKey := key + ":" + stepKey
							s.renderToolActivityRow(c, rowKey, step, colors)
						}
					})
			}
		})
}

func (s *State) renderToolActivityRow(c *ui.Context, rowKey string, step model.ToolStep, colors palette) {
	isFailed := isFailedToolStatus(step.Status)
	isRunning := !isFailed && !isTerminalToolStatus(step.Status)
	shape := toolShapeKind(step.Kind, step.Title)
	title, subtitle := formatToolStepDisplay(step)
	detail := formatToolDetail(step)
	hasDetail := detail != ""
	detailOpen := hasDetail && s.expandedToolRows[rowKey]

	timeText := formatToolDuration(step.StartedAt, step.FinishedAt)
	timeCol := colors.Text3
	titleCol := colors.Text
	shapeCol := colors.Text3

	switch {
	case isFailed:
		timeText = "失败"
		timeCol = colors.Danger
		shapeCol = colors.Danger
	case isRunning:
		timeText = "…"
		timeCol = colors.Accent
		titleCol = colors.Accent
		shapeCol = colors.Accent
	}

	renderRowContent := func() {
		// 16px kind shape glyph
		if isRunning {
			ui.Box(c).Size(16, 16).Center().Shrink(0).Children(func() {
				uiPulseDot(c.Key("tool-pulse-"+rowKey), colors.Accent, 6, true)
			})
		} else {
			ui.Box(c).Size(16, 16).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
				cx, cy := r.X+r.W/2, r.Y+r.H/2
				switch {
				case isFailed:
					p.Fill(ui.Rect{X: cx - 3, Y: cy - 3, W: 6, H: 6}, shapeCol, 3)
				case shape == toolShapeEdit:
					var diamond ui.Path
					const rad float32 = 4.2
					diamond.MoveTo(cx, cy-rad).
						LineTo(cx+rad, cy).
						LineTo(cx, cy+rad).
						LineTo(cx-rad, cy).
						Close()
					p.FillPath(&diamond, shapeCol)
				case shape == toolShapeRead:
					p.Fill(ui.Rect{X: cx - 2, Y: cy - 2, W: 4, H: 4}, shapeCol, 2)
				default:
					p.Fill(ui.Rect{X: cx - 3, Y: cy - 3, W: 6, H: 6}, shapeCol, 3)
				}
			})
		}

		// Humanized title + mono subtitle
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, title).
				FontSize(12).
				TextColor(titleCol).
				MaxLines(1).
				Ellipsis("…").
				Shrink(0)
			if subtitle != "" {
				ui.Text(c, subtitle).
					Font(fontMono).
					FontSize(11.5).
					TextColor(colors.Text3).
					MaxLines(1).
					Ellipsis("…").
					Grow(1).
					MinWidth(0)
			}
		})

		if timeText != "" {
			ui.Text(c, timeText).
				FontSize(11).
				TextColor(timeCol).
				FontFeatures("tnum").
				NoWrap().
				Shrink(0)
		}
	}

	if hasDetail {
		rowBtn := ui.ButtonBase(c.Key("act-row-"+rowKey)).
			FillWidth().
			Padding(4, 10).
			Gap(8).
			AlignItems(ui.Center).
			Label(title).
			Cursor(ui.CursorPointer).
			Transition(uiColorTransition)
		if rowBtn.Hovered() || rowBtn.Pressed() {
			rowBtn.Background(colors.Hover)
		}
		rowBtn.Children(renderRowContent)
		if rowBtn.Clicked() {
			s.chatList.HoldPlace()
			if s.expandedToolRows == nil {
				s.expandedToolRows = make(map[string]bool)
			}
			s.expandedToolRows[rowKey] = !detailOpen
		}
	} else {
		ui.Row(c.Key("act-row-"+rowKey)).
			FillWidth().
			Padding(4, 10).
			Gap(8).
			AlignItems(ui.Center).
			Children(renderRowContent)
	}

	if detailOpen {
		ui.Box(c.Key("act-detail-"+rowKey)).
			FillWidth().
			Padding(2, 10, 6, 34).
			Children(func() {
				ui.Box(c).
					FillWidth().
					Padding(8, 10).
					Radius(7).
					Background(colors.Canvas).
					Children(func() {
						ui.Text(c, detail).
							Font(fontMono).
							FontSize(11).
							LineHeight(1.55).
							TextColor(colors.Text2).
							Selectable()
					})
			})
	}
}

// --- Stream Event Cards ---

func (s *State) renderSegmentDivider(c *ui.Context, msg model.HistoryMessage, segOrdinal int, colors palette) {
	segKey := msg.ID
	if segKey == "" {
		segKey = fmt.Sprintf("seg-%d", segOrdinal)
	}
	expanded := s.expandedSegments[segKey]
	reasonLabel := humanizeRotationReason(msg.RotationReason, msg.Text)
	parts := []string{fmt.Sprintf("第 %d 段", segOrdinal), reasonLabel}
	if !msg.Timestamp.IsZero() {
		parts = append(parts, msg.Timestamp.Local().Format("15:04"))
	}
	summary := strings.Join(parts, " · ")
	chev := iconChevronDown
	if expanded {
		chev = iconChevronUp
	}

	ui.Column(c.Key("seg-div-" + segKey)).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Box(c).Grow(1).Height(1).BorderWidth(1, 0, 0, 0).BorderStyle(ui.BorderDashed).BorderColor(colors.LineStrong)
			btn := ui.ButtonBase(c.Key("seg-btn-"+segKey)).
				AlignItems(ui.Center).
				Gap(4).
				Padding(2, 4).
				Radius(6).
				Label(summary).
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			fg := colors.Text2
			if btn.Hovered() || btn.Pressed() {
				btn.Background(colors.Hover)
				fg = colors.Text
			}
			btn.Children(func() {
				ui.Text(c, summary).FontSize(11.5).TextColor(fg).FontFeatures("tnum").NoWrap()
				ui.Icon(c, chev).FontSize(12).TextColor(colors.Text3).Shrink(0)
			})
			if btn.Clicked() {
				s.chatList.HoldPlace()
				if s.expandedSegments == nil {
					s.expandedSegments = make(map[string]bool)
				}
				s.expandedSegments[segKey] = !expanded
			}
			ui.Box(c).Grow(1).Height(1).BorderWidth(1, 0, 0, 0).BorderStyle(ui.BorderDashed).BorderColor(colors.LineStrong)
		})

		if expanded {
			var metaParts []string
			if strings.TrimSpace(msg.SegmentID) != "" {
				metaParts = append(metaParts, "段号 "+strings.TrimSpace(msg.SegmentID))
			}
			if strings.TrimSpace(msg.RotationReason) != "" {
				metaParts = append(metaParts, "原因 "+strings.TrimSpace(msg.RotationReason))
			}
			if !msg.Timestamp.IsZero() {
				metaParts = append(metaParts, msg.Timestamp.Local().Format("2006-01-02 15:04:05"))
			}
			if len(metaParts) > 0 {
				ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
					ui.Text(c, strings.Join(metaParts, " · ")).
						Font(fontMono).
						FontSize(11).
						TextColor(colors.Text3).
						Selectable()
				})
			}
		}
	})
}

func (s *State) renderReminderStreamCard(c *ui.Context, msg model.HistoryMessage, colors palette, enqueue func(model.Command)) {
	remKey := msg.ID
	if remKey == "" {
		remKey = "rem-" + msg.ReminderID + "-" + msg.Text
	}
	dismissed := s.dismissedReminders[remKey]

	whenLabel := "提醒"
	if !msg.Timestamp.IsZero() {
		whenLabel = "提醒 · " + msg.Timestamp.Local().Format("15:04")
	}

	ui.Row(c.Key("stream-rem-"+remKey)).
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
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Text(c, whenLabel).
						FontSize(11.5).
						FontWeight(500).
						TextColor(colors.Accent).
						FontFeatures("tnum").
						NoWrap()
					if dismissed {
						ui.Text(c, "已确认").FontSize(11).TextColor(colors.Text3).NoWrap()
					}
				})
				ui.Text(c, msg.Text).
					FontSize(13.5).
					LineHeight(1.5).
					TextColor(colors.Text).
					Selectable()

				if !dismissed {
					ui.Row(c).Gap(6).Margin(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
						if uiChipButton(c, "stream-rem-ack-"+remKey, "知道了", false, colors).Clicked() {
							if s.dismissedReminders == nil {
								s.dismissedReminders = make(map[string]bool)
							}
							s.dismissedReminders[remKey] = true
						}
						if uiChipButton(c, "stream-rem-snooze-"+remKey, "10 分钟后再提醒", true, colors).Clicked() {
							if s.dismissedReminders == nil {
								s.dismissedReminders = make(map[string]bool)
							}
							s.dismissedReminders[remKey] = true
							fireAt := s.now().Add(10 * time.Minute)
							enqueue(model.Command{
								Kind:   model.CmdAddReminder,
								Text:   msg.Text,
								FireAt: &fireAt,
							})
						}
					})
				}
			})
		})
}

func (s *State) lastMasterMessageTextBeforeLocked(targetID string) string {
	last := ""
	for _, m := range s.messages {
		if targetID != "" && m.ID == targetID {
			if last != "" {
				return last
			}
			break
		}
		if m.Speaker == model.SpeakerMaster && strings.TrimSpace(m.Text) != "" {
			last = strings.TrimSpace(m.Text)
		}
	}
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].Speaker == model.SpeakerMaster && strings.TrimSpace(s.messages[i].Text) != "" {
			return strings.TrimSpace(s.messages[i].Text)
		}
	}
	return ""
}

func (s *State) renderErrorStreamRow(c *ui.Context, msg model.HistoryMessage, colors palette, enqueue func(model.Command)) {
	errKey := msg.ID
	if errKey == "" {
		errKey = "err-" + msg.Text
	}
	retryText := s.lastMasterMessageTextBeforeLocked(msg.ID)

	headline := strings.TrimSpace(msg.Text)
	rawDetail := ""
	if strings.Contains(headline, "\n") {
		parts := strings.SplitN(headline, "\n", 2)
		headline = strings.TrimSpace(parts[0])
		rawDetail = strings.TrimSpace(parts[1])
	}
	if headline == "" {
		headline = "这次回复未能完成。"
	}

	var metaParts []string
	if !msg.Timestamp.IsZero() {
		metaParts = append(metaParts, msg.Timestamp.Local().Format("15:04"))
	}
	if rawDetail != "" {
		metaParts = append(metaParts, trimSingleLine(rawDetail, 56))
	}

	ui.Row(c.Key("stream-err-" + errKey)).
		FillWidth().
		AlignItems(ui.Start).
		Gap(8).
		Children(func() {
			ui.Box(c).Margin(2, 0, 0, 0).Shrink(0).Children(func() {
				ui.Icon(c, iconCircleAlert).FontSize(16).TextColor(colors.Danger)
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, headline).
					FontSize(12.5).
					LineHeight(1.5).
					TextColor(colors.Danger).
					Selectable()
				if len(metaParts) > 0 {
					ui.Text(c, strings.Join(metaParts, " · ")).
						FontSize(11.5).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						MaxLines(2).
						Ellipsis("…")
				}
			})
			if retryText != "" {
				if uiChipButton(c, "stream-err-retry-"+errKey, "重试", false, colors).Clicked() {
					enqueue(model.Command{
						Kind: model.CmdSendMessage,
						Text: retryText,
					})
				}
			}
		})
}

// --- Welcome-Back card ---

func (s *State) welcomeBackBulletsLocked(lastTS time.Time) []string {
	var bullets []string

	// 1. Reminders fired during absence or active upcoming reminders.
	var firedDuring []model.Reminder
	var activeUpcoming []model.Reminder
	for _, r := range s.reminders {
		if r.Status == model.ReminderFired && !r.LastFiredAt.IsZero() && r.LastFiredAt.After(lastTS) {
			firedDuring = append(firedDuring, r)
		} else if r.Status == model.ReminderActive {
			activeUpcoming = append(activeUpcoming, r)
		}
	}
	if len(firedDuring) > 0 {
		rem := firedDuring[len(firedDuring)-1]
		bullets = append(bullets, fmt.Sprintf("离开期间 %s 提醒过：%s", rem.LastFiredAt.Local().Format("15:04"), trimSingleLine(rem.Text, 32)))
	} else if len(activeUpcoming) > 0 {
		rem := activeUpcoming[0]
		if len(activeUpcoming) == 1 {
			bullets = append(bullets, "待办提醒："+trimSingleLine(rem.Text, 32))
		} else {
			bullets = append(bullets, fmt.Sprintf("还有 %d 条待办提醒，最近一条：%s", len(activeUpcoming), trimSingleLine(rem.Text, 28)))
		}
	}

	// 2. Recent topic snippet from last chat message.
	for i := len(s.messages) - 1; i >= 0; i-- {
		m := s.messages[i]
		if m.Kind != model.MessageKindChat {
			continue
		}
		if m.Speaker == model.SpeakerMaster || m.Speaker == model.SpeakerDot {
			snippet := trimSingleLine(strings.ReplaceAll(m.Text, "**", ""), 34)
			if snippet != "" && utf8.RuneCountInString(snippet) > 0 {
				bullets = append(bullets, "上次聊到："+snippet)
				break
			}
		}
	}
	return bullets
}

func (s *State) renderWelcomeBackCard(c *ui.Context, gap time.Duration, lastTS time.Time, colors palette, enqueue func(model.Command)) {
	bullets := s.welcomeBackBulletsLocked(lastTS)

	ui.Column(c.Key("welcome-back-card")).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(12).
		Padding(12, 14).
		Gap(8).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "欢迎回来").
					Font(fontDisplay).
					FontSize(14).
					FontWeight(600).
					TextColor(colors.Text).
					NoWrap()
				ui.Text(c, "离开了 "+formatAwayDuration(gap)).
					FontSize(12).
					TextColor(colors.Text3).
					FontFeatures("tnum").
					NoWrap()
			})

			if len(bullets) > 0 {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					for i, b := range bullets {
						ui.Row(c.Key(fmt.Sprintf("wb-bullet-%d", i))).FillWidth().AlignItems(ui.Start).Gap(7).Children(func() {
							ui.Box(c).Margin(7, 0, 0, 2).Shrink(0).Children(func() {
								uiDot(c, colors.Text3, 4)
							})
							ui.Text(c, b).
								FontSize(13).
								LineHeight(1.5).
								TextColor(colors.Text).
								Grow(1)
						})
					}
				})
			}

			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				if uiChipButton(c, "welcome-continue", "继续聊", false, colors).Clicked() {
					s.dismissedWelcome = true
				}
				if gap >= welcomeRotateGap {
					if uiChipButton(c, "welcome-rotate", "换段，重新开始", true, colors).Clicked() {
						s.dismissedWelcome = true
						enqueue(model.Command{
							Kind:   model.CmdRotateSegment,
							Reason: "welcome_back",
						})
					}
				}
			})
		})
}
