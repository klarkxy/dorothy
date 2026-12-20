package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

func (d *KanbanDeliverablesController) renderFromBootstrap(boot *SystemViewBootstrap, dark bool) string {
	d.mu.RLock()
	nav := d.nav
	var snap *TaskDeliverableSnapshot
	if nav.ActiveTaskID != "" {
		if s, ok := d.cacheByTask[nav.ActiveTaskID]; ok && s != nil {
			cp := cloneTaskDeliverableSnapshot(*s)
			snap = &cp
		}
	}
	var activeSess *OpenDiffSession
	if nav.ActiveDiffSessionID != "" {
		activeSess = d.diffSessions[nav.ActiveDiffSessionID].clone()
	}
	var activeConflict *DiffWriteConflict
	if nav.ActiveDiffSessionID != "" {
		for _, c := range d.conflicts {
			if c.DiffSessionID == nav.ActiveDiffSessionID && !c.Resolved {
				if activeConflict == nil || c.CreatedAt.After(activeConflict.CreatedAt) {
					cp := *c
					activeConflict = &cp
				}
			}
		}
	}
	d.mu.RUnlock()

	if snap == nil {
		return ""
	}
	viewID := ""
	var navEpoch uint64
	origin := d.kanban.origin
	if boot != nil {
		viewID = boot.ViewID
		navEpoch = boot.NavEpoch
		if boot.Origin != "" {
			origin = boot.Origin
		}
	}
	htmlDoc := RenderKanbanDeliverablesDocument(*snap, activeSess, activeConflict, nav, viewID, navEpoch, origin, dark)
	d.mu.Lock()
	d.darkTheme = dark
	d.lastRenderHTML = htmlDoc
	d.mu.Unlock()
	return htmlDoc
}

// SetViewport updates the simulated or real viewport dimensions, automatically
// toggling narrow-screen overlay mode vs wide split-pane mode via SidebarManager.
func (d *KanbanDeliverablesController) SetViewport(width, height int) {
	if width <= 0 {
		width = p401WideWidthPx
	}
	if height <= 0 {
		height = p401DefaultHeightPx
	}
	narrow := width < wideSplitBreakpoint
	d.kanban.sidebar.SetWideLayoutMode(!narrow)

	d.mu.Lock()
	d.nav.ViewportWidth = width
	d.nav.ViewportHeight = height
	d.nav.NarrowMode = narrow
	d.recordTraceLocked("viewport_changed", fmt.Sprintf("%dx%d narrow=%t", width, height, narrow))
	d.mu.Unlock()
}

// SaveChatReturnPosition captures master's current chat scroll row, unsent draft,
// attachment count, and composer focus prior to opening or focusing Kanban deliverables.
func (d *KanbanDeliverablesController) SaveChatReturnPosition(scrollRow int, followEnd bool, draft string, composerFocused bool) {
	if d.kanban.state != nil {
		d.kanban.state.mu.Lock()
		d.kanban.state.chatScrollSavedRow = scrollRow
		d.kanban.state.chatFollowEnd = followEnd
		d.kanban.state.chatInput = draft
		attachCount := len(d.kanban.state.attachments)
		d.kanban.state.mu.Unlock()

		d.mu.Lock()
		d.nav.ChatReturn = ChatReturnState{
			ChatScrollRow:        scrollRow,
			ChatFollowEnd:        followEnd,
			ChatDraft:            draft,
			ComposerFocused:      composerFocused,
			ChatAttachmentsCount: attachCount,
		}
		d.recordTraceLocked("save_chat_return", fmt.Sprintf("row=%d draft_len=%d focus=%t", scrollRow, len(draft), composerFocused))
		d.mu.Unlock()
		return
	}

	d.mu.Lock()
	d.nav.ChatReturn = ChatReturnState{
		ChatScrollRow:   scrollRow,
		ChatFollowEnd:   followEnd,
		ChatDraft:       draft,
		ComposerFocused: composerFocused,
	}
	d.recordTraceLocked("save_chat_return", fmt.Sprintf("row=%d draft_len=%d focus=%t", scrollRow, len(draft), composerFocused))
	d.mu.Unlock()
}

// --- Return Navigation, Keyboard & Focus Handling (P4-01 step 1, V4-01) ---

// SwitchTab switches the active deliverables sub-tab ("summary"|"diff"|"checks"|"artifacts").
func (d *KanbanDeliverablesController) SwitchTab(tab string) error {
	switch strings.TrimSpace(tab) {
	case "summary", "diff", "checks", "artifacts":
	default:
		return fmt.Errorf("kanban deliverables: unsupported tab %q", tab)
	}
	d.mu.Lock()
	d.nav.ActiveTab = strings.TrimSpace(tab)
	d.nav.FocusedControlID = "tab-" + d.nav.ActiveTab
	d.recordTraceLocked("switch_tab", d.nav.ActiveTab)
	d.mu.Unlock()
	d.pushDeliverablesDOM()
	return nil
}

// BackToKanbanCards leaves the deliverables sub-view and restores the saved Kanban
// card selection, scroll position, filter draft, and focused card element (P4-01 step 1).
func (d *KanbanDeliverablesController) BackToKanbanCards() KanbanReturnState {
	d.mu.Lock()
	ret := d.nav.KanbanReturn
	d.nav.SubView = "cards"
	d.nav.FocusedControlID = ret.FocusedCardElementID
	if d.nav.FocusedControlID == "" && ret.SelectedTaskID != "" {
		d.nav.FocusedControlID = "card-" + ret.SelectedTaskID
	}
	d.recordTraceLocked("back_to_cards", fmt.Sprintf("task=%s scroll=%.0f focus=%s", ret.SelectedTaskID, ret.KanbanScrollY, d.nav.FocusedControlID))
	d.mu.Unlock()

	if ret.SelectedTaskID != "" {
		_, _ = d.kanban.SelectCard(ret.SelectedTaskID)
	}
	_ = d.kanban.sidebar.SetPanelScroll(d.kanban.appID, ret.KanbanScrollY)
	if ret.KanbanFilterDraft != "" {
		_ = d.kanban.sidebar.SetPanelDraft(d.kanban.appID, ret.KanbanFilterDraft)
	}
	d.kanban.pushRenderedDOM()
	return ret
}

// BackToChat returns focus to the main chat conversation (hiding the side overlay
// in narrow mode) while restoring chat scroll position, unsent draft, and composer
// focus — without losing the open Kanban deliverables session (P4-01 step 1, V4-01).
func (d *KanbanDeliverablesController) BackToChat() ChatReturnState {
	d.mu.Lock()
	ret := d.nav.ChatReturn
	d.nav.NarrowShowingSide = false
	d.nav.FocusedControlID = "chat-composer"
	d.recordTraceLocked("back_to_chat", fmt.Sprintf("row=%d draft_len=%d narrow=%t", ret.ChatScrollRow, len(ret.ChatDraft), d.nav.NarrowMode))
	d.mu.Unlock()

	if d.kanban.state != nil {
		d.kanban.state.mu.Lock()
		d.kanban.state.chatScrollSavedRow = ret.ChatScrollRow
		d.kanban.state.chatFollowEnd = ret.ChatFollowEnd
		d.kanban.state.chatInput = ret.ChatDraft
		d.kanban.state.mu.Unlock()
		d.kanban.state.BackToChatFromSide()
	} else {
		d.kanban.sidebar.BackToChat()
	}
	return ret
}

// HandleKeyboardShortcut processes keyboard navigation inside the Kanban deliverables
// view (Escape, Tab/Shift+Tab, j/k or ArrowDown/ArrowUp, [/], Enter) and records
// focus transitions for V4-01 accessibility/keyboard verification.
func (d *KanbanDeliverablesController) HandleKeyboardShortcut(ctx context.Context, key string, shift bool) KeyboardEventResult {
	k := strings.TrimSpace(key)
	d.mu.RLock()
	nav := d.nav
	var snap *TaskDeliverableSnapshot
	if s, ok := d.cacheByTask[nav.ActiveTaskID]; ok && s != nil {
		cp := cloneTaskDeliverableSnapshot(*s)
		snap = &cp
	}
	d.mu.RUnlock()

	res := KeyboardEventResult{
		Key:          k,
		Shift:        shift,
		SubViewAfter: nav.SubView,
		FocusedAfter: nav.FocusedControlID,
	}

	switch k {
	case "Escape":
		res.Handled = true
		if nav.SubView == "deliverables" {
			ret := d.BackToKanbanCards()
			res.Action = "back_to_cards"
			res.ReturnedToCards = true
			res.SubViewAfter = "cards"
			res.FocusedAfter = firstNonEmptyKanban(ret.FocusedCardElementID, "card-"+ret.SelectedTaskID)
		} else {
			d.BackToChat()
			res.Action = "back_to_chat"
			res.ReturnedToChat = true
			res.SubViewAfter = "cards"
			res.FocusedAfter = "chat-composer"
		}
		return res

	case "Tab":
		d.mu.Lock()
		order := d.nav.FocusableOrder
		if len(order) > 0 {
			idx := slices.Index(order, d.nav.FocusedControlID)
			if idx < 0 {
				idx = 0
			} else if shift {
				idx = (idx - 1 + len(order)) % len(order)
			} else {
				idx = (idx + 1) % len(order)
			}
			d.nav.FocusedControlID = order[idx]
			res.Handled = true
			if shift {
				res.Action = "focus_prev"
			} else {
				res.Action = "focus_next"
			}
			res.FocusedAfter = d.nav.FocusedControlID
			d.recordTraceLocked("keyboard_tab", d.nav.FocusedControlID)
		}
		d.mu.Unlock()
		return res

	case "j", "ArrowDown", "k", "ArrowUp":
		if nav.SubView != "deliverables" || snap == nil || len(snap.Files) == 0 {
			return res
		}
		curIdx := 0
		if strings.HasPrefix(nav.FocusedControlID, "file-item-") {
			_, _ = fmt.Sscanf(nav.FocusedControlID, "file-item-%d", &curIdx)
		} else if sess, ok := d.DiffSession(nav.ActiveDiffSessionID); ok {
			for i, f := range snap.Files {
				if f.Path == sess.FilePath {
					curIdx = i
					break
				}
			}
		}
		if k == "j" || k == "ArrowDown" {
			curIdx = (curIdx + 1) % len(snap.Files)
		} else {
			curIdx = (curIdx - 1 + len(snap.Files)) % len(snap.Files)
		}
		targetFile := snap.Files[curIdx].Path
		if sess, err := d.OpenFileDiff(ctx, snap.TaskID, snap.Base.ArtifactVersion, targetFile); err == nil {
			d.mu.Lock()
			d.nav.FocusedControlID = fmt.Sprintf("file-item-%d", curIdx)
			d.recordTraceLocked("keyboard_file_nav", fmt.Sprintf("key=%s file=%s", k, targetFile))
			d.mu.Unlock()
			res.Handled = true
			res.Action = "select_file"
			res.ActiveFileAfter = sess.FilePath
			res.FocusedAfter = fmt.Sprintf("file-item-%d", curIdx)
		}
		return res

	case "]", "[":
		if nav.SubView != "deliverables" || nav.ActiveDiffSessionID == "" {
			return res
		}
		sess, ok := d.DiffSession(nav.ActiveDiffSessionID)
		if !ok {
			return res
		}
		if sess.IsLarge && !sess.IsBinary && !sess.IsMissing {
			nextOff := nav.FileSliceOffsetBytes
			if k == "]" {
				nextOff += d.defaultSliceSize
			} else {
				nextOff -= d.defaultSliceSize
				if nextOff < 0 {
					nextOff = 0
				}
			}
			if sl, err := d.ReadFileSlice(sess.DiffSessionID, nextOff, d.defaultSliceSize); err == nil {
				res.Handled = true
				res.Action = "page_file_slice"
				res.SliceOffsetAfter = sl.OffsetBytes
			}
		} else {
			nextLine := nav.DiffSliceStartLine
			if k == "]" {
				nextLine += DefaultDiffSliceLines
			} else {
				nextLine -= DefaultDiffSliceLines
				if nextLine < 0 {
					nextLine = 0
				}
			}
			if sl, err := d.ReadDiffSlice(sess.DiffSessionID, nextLine, DefaultDiffSliceLines); err == nil {
				res.Handled = true
				res.Action = "page_diff_slice"
				res.SliceOffsetAfter = int64(sl.StartLine)
			}
		}
		return res
	}

	return res
}

// NavigationState returns a deep copy of the current navigation, focus, and return state.
func (d *KanbanDeliverablesController) NavigationState() DeliverablesNavigationState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	cp := d.nav
	cp.FocusableOrder = slices.Clone(d.nav.FocusableOrder)
	return cp
}

// InteractionTrace returns a copy of the recorded narrow-screen, keyboard, and focus trace.
func (d *KanbanDeliverablesController) InteractionTrace() []UIInteractionTraceEntry {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]UIInteractionTraceEntry, len(d.trace))
	copy(out, d.trace)
	return out
}

// Metrics returns a snapshot of P4-01 deliverable & safety metrics.
func (d *KanbanDeliverablesController) Metrics() DeliverablesMetrics {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.metrics
}

// FollowUps returns all recorded version-anchored diff follow-up submissions.
func (d *KanbanDeliverablesController) FollowUps() []DiffFollowUpResult {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]DiffFollowUpResult, len(d.followUps))
	copy(out, d.followUps)
	return out
}

// HandleViewCommand validates the live Kanban WebView binding and dispatches P4-01
// deliverable/diff actions (or delegates standard card actions to KanbanApp).
func (d *KanbanDeliverablesController) HandleViewCommand(ctx context.Context, cmd DeliverablesViewCommand) (any, error) {
	act := strings.TrimSpace(cmd.Action)
	if IsPrivilegedForbiddenAction(ViewAction(act)) {
		return nil, ErrViewPrivilegedForbidden
	}

	binding, ok := d.kanban.sidebar.BindingForViewID(cmd.ViewID)
	if !ok || binding.Revoked || binding.AppID != d.kanban.appID {
		return nil, ErrViewChannelRevoked
	}
	if cmd.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(cmd.ChannelToken, binding.ChannelToken) {
		return nil, ErrViewChannelRevoked
	}
	normOrigin, valid := NormalizeOrigin(cmd.Origin)
	if !valid || normOrigin != binding.Origin || normOrigin != d.kanban.origin {
		return nil, ErrViewOriginMismatch
	}

	switch act {
	case "open_deliverables":
		return d.OpenTaskDeliverables(ctx, cmd.TaskID, cmd.ArtifactVersion, false)
	case "open_diff":
		return d.OpenFileDiff(ctx, cmd.TaskID, cmd.ArtifactVersion, cmd.FilePath)
	case "read_file_slice":
		return d.ReadFileSlice(cmd.DiffSessionID, cmd.OffsetBytes, cmd.LimitBytes)
	case "read_diff_slice":
		return d.ReadDiffSlice(cmd.DiffSessionID, cmd.StartLine, cmd.MaxLines)
	case "open_external_tool":
		return d.OpenInOriginalTool(ctx, cmd.DiffSessionID, cmd.ToolID, cmd.Line)
	case "append_followup":
		return d.AppendDiffFollowUp(ctx, cmd.DiffSessionID, cmd.Text, "", cmd.Interrupt, cmd.ExpectedControlVersion)
	case "takeover_diff_segment":
		var exp int64
		if cmd.ExpectedControlVersion != nil {
			exp = *cmd.ExpectedControlVersion
		}
		return d.TakeoverBoundSegmentForDiff(ctx, cmd.DiffSessionID, exp, cmd.Controller, cmd.Reason)
	case "direct_diff_message":
		return d.SendDirectInputToTakenOverDiff(ctx, cmd.DiffSessionID, cmd.Text, cmd.ExpectedControlVersion)
	case "check_freshness":
		return d.CheckDiffFreshness(cmd.DiffSessionID)
	case "writeback_diff":
		return d.AttemptDiffWriteBack(ctx, DiffWriteBackRequest{
			DiffSessionID:           cmd.DiffSessionID,
			ExpectedArtifactVersion: cmd.ExpectedArtifactVersion,
			ExpectedFileSHA256:      cmd.ExpectedFileSHA256,
			ProposedContent:         cmd.ProposedContent,
			Reason:                  cmd.Reason,
		})
	case "relocate_latest":
		return d.RelocateDiffToLatest(ctx, cmd.DiffSessionID)
	case "switch_tab":
		return nil, d.SwitchTab(cmd.Tab)
	case "back_to_cards":
		return d.BackToKanbanCards(), nil
	case "back_to_chat":
		return d.BackToChat(), nil
	default:
		return d.kanban.HandleViewCommand(ctx, KanbanViewCommand{
			ViewID:                 cmd.ViewID,
			NavEpoch:               cmd.NavEpoch,
			Origin:                 cmd.Origin,
			ChannelToken:           cmd.ChannelToken,
			Action:                 cmd.Action,
			TaskID:                 cmd.TaskID,
			ExpectedVersion:        cmd.ExpectedVersion,
			ExpectedControlVersion: cmd.ExpectedControlVersion,
			Controller:             cmd.Controller,
			Text:                   cmd.Text,
			Reason:                 cmd.Reason,
		})
	}
}

func (d *KanbanDeliverablesController) pushDeliverablesDOM() {
	d.mu.RLock()
	nav := d.nav
	var snap *TaskDeliverableSnapshot
	if nav.ActiveTaskID != "" {
		if s, ok := d.cacheByTask[nav.ActiveTaskID]; ok && s != nil {
			cp := cloneTaskDeliverableSnapshot(*s)
			snap = &cp
		}
	}
	var activeSess *OpenDiffSession
	if nav.ActiveDiffSessionID != "" {
		activeSess = d.diffSessions[nav.ActiveDiffSessionID].clone()
	}
	var activeConflict *DiffWriteConflict
	if nav.ActiveDiffSessionID != "" {
		for _, c := range d.conflicts {
			if c.DiffSessionID == nav.ActiveDiffSessionID && !c.Resolved {
				if activeConflict == nil || c.CreatedAt.After(activeConflict.CreatedAt) {
					cp := *c
					activeConflict = &cp
				}
			}
		}
	}
	d.mu.RUnlock()

	if nav.SubView != "deliverables" || snap == nil {
		return
	}

	dark := d.kanban.effectiveDark()
	d.kanban.mu.RLock()
	cards := d.kanban.cardsSliceLocked()
	d.kanban.mu.RUnlock()

	projTasks := make([]ViewTaskProjection, 0, len(cards))
	for _, c := range cards {
		projTasks = append(projTasks, ViewTaskProjection{
			ID:     c.TaskID,
			Title:  c.Title,
			Status: string(c.DisplayPhase),
		})
	}

	viewID := ""
	var navEpoch uint64
	origin := d.kanban.origin
	if binding, ok := d.kanban.sidebar.BindingFor(d.kanban.appID); ok {
		viewID = binding.ViewID
		navEpoch = binding.NavEpoch
		if binding.Origin != "" {
			origin = binding.Origin
		}
	}

	htmlDoc := RenderKanbanDeliverablesDocument(*snap, activeSess, activeConflict, nav, viewID, navEpoch, origin, dark)
	d.mu.Lock()
	d.darkTheme = dark
	d.lastRenderHTML = htmlDoc
	d.mu.Unlock()

	d.kanban.updateCatalogPresentation(projTasks, "")
	d.kanban.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
}

func (d *KanbanDeliverablesController) recordTraceLocked(event, note string) {
	entry := UIInteractionTraceEntry{
		Timestamp:     d.now().UTC(),
		Event:         event,
		ViewportWidth: d.nav.ViewportWidth,
		NarrowMode:    d.nav.NarrowMode,
		SubView:       d.nav.SubView,
		FocusedID:     d.nav.FocusedControlID,
		Note:          note,
	}
	if len(d.trace) >= maxKanbanAuditEntries {
		d.trace = append(d.trace[1:], entry)
	} else {
		d.trace = append(d.trace, entry)
	}
}

func buildFocusableOrder(snap *TaskDeliverableSnapshot, activeDiffSessionID string) []string {
	order := []string{"btn-back-chat", "btn-back-cards", "tab-summary", "tab-diff", "tab-checks", "tab-artifacts"}
	if snap != nil {
		for i := range snap.Files {
			order = append(order, fmt.Sprintf("file-item-%d", i))
		}
	}
	if activeDiffSessionID != "" {
		order = append(order, "btn-open-external", "input-followup", "btn-submit-followup", "btn-takeover-segment")
	}
	return order
}
