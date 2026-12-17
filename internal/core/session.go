package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
)

const (
	handoffTimeout      = 45 * time.Second
	cancelCallTimeout   = 5 * time.Second
	maxSummaryLength    = 160
	wakeupCognitionCap  = 30
)

// needsRotationBeforeDelivery evaluates D40 pre-delivery rotation conditions:
// initial session, explicit NeedsRotation flag, harness/model mismatch,
// calendar day rollover, or idle expiry above token threshold.
func needsRotationBeforeDelivery(seg model.SegmentState, cfg model.AppConfig, now time.Time) (bool, string) {
	if strings.TrimSpace(seg.ACPSessionID) == "" || strings.TrimSpace(seg.SegmentID) == "" {
		return true, "initial_session"
	}
	if seg.NeedsRotation {
		reason := strings.TrimSpace(seg.RotationReason)
		if reason == "" {
			reason = "needs_rotation"
		}
		return true, reason
	}
	if seg.Harness != "" && seg.Harness != cfg.Harness.Kind {
		return true, "harness_switched"
	}
	if cfg.Harness.Model != "" && seg.Model != "" && seg.Model != cfg.Harness.Model {
		return true, "model_switched"
	}
	if !seg.LastReplyAt.IsZero() {
		lastLocal := seg.LastReplyAt.In(now.Location())
		y1, m1, d1 := lastLocal.Date()
		y2, m2, d2 := now.Date()
		if (y1 != y2 || m1 != m2 || d1 != d2) && lastLocal.Before(now) {
			return true, "day_rollover"
		}
		if cfg.Rotation.IdleMinutes > 0 &&
			now.Sub(seg.LastReplyAt) >= time.Duration(cfg.Rotation.IdleMinutes)*time.Minute &&
			seg.EstimatedTokens >= cfg.Rotation.IdleMinTokens {
			return true, "idle_expired"
		}
	}
	return false, ""
}

// deliverTurn executes a single master message or proactive reminder turn on
// the hidden continuous ACP session, rotating or restoring per D39/D40.
func (e *Engine) deliverTurn(ctx context.Context, triggerKind, msgID, text string) error {
	e.acpMu.Lock()
	defer e.acpMu.Unlock()

	e.setBusyState(true)
	defer e.setBusyState(false)

	cfg := e.getConfig()
	seg, err := e.store.GetSegmentState()
	if err != nil {
		e.emitError(fmt.Sprintf("load segment state: %v", err))
		return err
	}

	now := e.now()
	shouldRotate, reason := needsRotationBeforeDelivery(seg, cfg, now)
	isFreshSegment := false

	// Branch 1: Attempt to reuse or D39-restore the existing ACP session.
	if !shouldRotate && strings.TrimSpace(seg.ACPSessionID) != "" {
		if e.acpClient == nil || !e.acpClient.Alive() {
			client, startErr := e.startACPClientLocked(ctx, cfg)
			if startErr != nil {
				e.emitError(fmt.Sprintf("start agent: %v", startErr))
				return startErr
			}
			_, restoreErr := client.RestoreSession(ctx, seg.ACPSessionID, cfg.WorkspaceDir, cfg.Harness.Model, cfg.Harness.Effort)
			if restoreErr != nil {
				// Restore failed: close the fresh process (it has no warm session to hand off)
				// and fall back cleanly to segment rotation.
				_ = e.closeACPClientLocked()
				shouldRotate = true
				reason = "restore_failed"
			}
		}
	}

	// Branch 2: Rotate into a fresh ACP segment with 3-tense wakeup.
	if shouldRotate {
		handoff := seg.HandoffSummary
		if e.acpClient != nil && e.acpClient.Alive() && seg.ACPSessionID != "" && seg.TurnCount > 0 {
			if fresh, hErr := e.generateHandoffLocked(ctx, seg.ACPSessionID); hErr == nil && strings.TrimSpace(fresh) != "" {
				handoff = strings.TrimSpace(fresh)
			}
		}

		// Close old ACP process only; keep managed browser alive across rotations (D33).
		_ = e.closeACPClientLocked()

		client, startErr := e.startACPClientLocked(ctx, cfg)
		if startErr != nil {
			e.emitError(fmt.Sprintf("start agent for rotation (%s): %v", reason, startErr))
			return startErr
		}

		newSessionID, sessErr := client.NewSession(ctx, cfg.WorkspaceDir, cfg.Harness.Model, cfg.Harness.Effort)
		if sessErr != nil {
			_ = e.closeACPClientLocked()
			e.emitError(fmt.Sprintf("create new session: %v", sessErr))
			return sessErr
		}

		newSegID, idErr := e.store.NextSegmentID()
		if idErr != nil {
			_ = e.closeACPClientLocked()
			e.emitError(fmt.Sprintf("allocate segment id: %v", idErr))
			return idErr
		}

		seg, err = e.updateSegmentState(func(st *model.SegmentState) {
			st.SegmentID = newSegID
			st.ACPSessionID = newSessionID
			st.Harness = cfg.Harness.Kind
			st.Model = cfg.Harness.Model
			st.CreatedAt = now.UTC()
			st.TurnCount = 0
			st.EstimatedTokens = 0
			st.HandoffSummary = handoff
			st.NeedsRotation = false
			st.RotationReason = ""
		})
		if err != nil {
			e.emitError(fmt.Sprintf("save rotated segment state: %v", err))
			return err
		}
		isFreshSegment = true
	}

	client := e.acpClient
	if client == nil {
		err := errors.New("core: acp client unavailable")
		e.emitError(err.Error())
		return err
	}

	// Build prompt payload.
	var promptText string
	var consumedPendingNotes string
	if isFreshSegment {
		agreements, _ := e.store.ListAgreements(false)
		cognitions, _ := e.store.TopCognitions(wakeupCognitionCap)
		reminders, _ := e.store.ListReminders(false)
		dreamState, _ := e.store.GetDreamState()
		recentMsgs := e.recentMessagesExcluding(cfg.Rotation.RecentTurns, msgID)
		browserSummary := ""
		if e.browser != nil {
			browserSummary = e.browser.Summary()
		}
		consumedPendingNotes = strings.TrimSpace(dreamState.PendingAgreementNotes)
		promptText = persona.BuildWakeupPrompt(persona.WakeupInput{
			Now:                   now,
			HandoffSummary:        seg.HandoffSummary,
			RecentMessages:        recentMsgs,
			Reminders:             reminders,
			BrowserSummary:        browserSummary,
			Agreements:            agreements,
			Cognitions:            cognitions,
			PendingAgreementNotes: consumedPendingNotes,
			TriggerKind:           triggerKind,
			CurrentMsgID:          msgID,
			CurrentText:           text,
		})
	} else if triggerKind == "reminder" {
		promptText = persona.FormatReminderTurn(text)
	} else {
		promptText = persona.FormatMasterTurn(msgID, text)
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	e.setActiveTurn(seg.ACPSessionID, turnCancel)
	defer func() {
		turnCancel()
		e.clearActiveTurn()
	}()

	var replyBuf strings.Builder
	var toolsRun []string
	toolsSeen := make(map[string]struct{})
	recordTool := func(label string) {
		label = strings.TrimSpace(label)
		if label == "" {
			return
		}
		if _, exists := toolsSeen[label]; exists {
			return
		}
		toolsSeen[label] = struct{}{}
		toolsRun = append(toolsRun, label)
	}

	stopReason, promptErr := client.Prompt(turnCtx, seg.ACPSessionID, promptText, func(ev model.TurnEvent) {
		evCopy := ev
		switch ev.Type {
		case model.TurnEventTextDelta:
			replyBuf.WriteString(ev.Text)
			e.broadcast(model.Event{
				Kind:      model.EventTurnDelta,
				Timestamp: e.now().UTC(),
				Turn:      &evCopy,
			})
		case model.TurnEventThoughtDelta:
			e.broadcast(model.Event{
				Kind:      model.EventTurnDelta,
				Timestamp: e.now().UTC(),
				Turn:      &evCopy,
			})
		case model.TurnEventToolStart, model.TurnEventToolUpdate, model.TurnEventPermissionAutoAllowed:
			label := ev.ToolTitle
			if label == "" {
				label = ev.ToolKind
			}
			recordTool(label)
			e.broadcast(model.Event{
				Kind:      model.EventTurnTool,
				Timestamp: e.now().UTC(),
				Turn:      &evCopy,
			})
		case model.TurnEventError:
			e.emitError(ev.Text)
		}
	})

	if promptErr != nil {
		if errors.Is(promptErr, context.Canceled) && ctx.Err() == nil {
			doneEv := model.TurnEvent{
				Type:       model.TurnEventTurnDone,
				StopReason: "cancelled",
			}
			e.broadcast(model.Event{
				Kind:      model.EventTurnDone,
				Timestamp: e.now().UTC(),
				Turn:      &doneEv,
			})
		}
		e.emitError(fmt.Sprintf("agent prompt failed: %v", promptErr))
		return promptErr
	}

	doneEv := model.TurnEvent{
		Type:       model.TurnEventTurnDone,
		StopReason: stopReason,
	}
	e.broadcast(model.Event{
		Kind:      model.EventTurnDone,
		Timestamp: e.now().UTC(),
		Turn:      &doneEv,
	})

	replyText := strings.TrimSpace(replyBuf.String())
	resultSummary := formatToolSummary(toolsRun)

	var dotMsg model.HistoryMessage
	if replyText != "" {
		dotMsg, err = e.history.Append(model.SpeakerDot, replyText, seg.SegmentID, resultSummary)
		if err != nil {
			e.emitError(fmt.Sprintf("append dot reply: %v", err))
			return err
		}
		e.broadcast(model.Event{
			Kind:      model.EventMessageAdded,
			Timestamp: e.now().UTC(),
			Message:   &dotMsg,
		})
	}

	// Clear pending dream agreement notes once delivered in a fresh wakeup turn.
	if isFreshSegment && consumedPendingNotes != "" {
		e.clearPendingAgreementNotes(consumedPendingNotes)
	}

	// afterTurn update: read-modify-write under segMu so concurrent NeedsRotation
	// flags from UI memory edits or dream updates are preserved.
	replyTime := e.now().UTC()
	turnTokens := persona.EstimateTokens(promptText) + persona.EstimateTokens(replyText)
	lastMsgID := dotMsg.ID
	if lastMsgID == "" {
		lastMsgID = msgID
	}

	_, err = e.updateSegmentState(func(st *model.SegmentState) {
		st.TurnCount++
		st.EstimatedTokens += turnTokens
		st.LastReplyAt = replyTime
		if lastMsgID != "" {
			st.LastHistoryMsgID = lastMsgID
		}
		if cfg.Rotation.MaxTokens > 0 && st.EstimatedTokens >= cfg.Rotation.MaxTokens {
			st.NeedsRotation = true
			if st.RotationReason == "" {
				st.RotationReason = "max_tokens"
			}
		}
		if cfg.Rotation.MaxTurns > 0 && st.TurnCount >= cfg.Rotation.MaxTurns {
			st.NeedsRotation = true
			if st.RotationReason == "" {
				st.RotationReason = "max_turns"
			}
		}
	})
	if err != nil {
		e.emitError(fmt.Sprintf("update segment state after turn: %v", err))
		return err
	}

	e.setLastError("")
	e.emitStatusChanged()
	return nil
}

// RotateNow performs explicit segment rotation. When force is false it marks
// NeedsRotation for lazy rotation before the next turn. When force is true it
// generates a fresh handoff if the live session has turns, closes the old ACP
// process (keeping the browser alive), clears ACPSessionID, and sets
// NeedsRotation=true so the next turn opens a brand-new ACP session with a
// full 3-tense wakeup prompt.
func (e *Engine) RotateNow(ctx context.Context, reason string, force bool) (model.SegmentState, error) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentState{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "manual_rotate"
	}

	if !force {
		st, err := e.markNeedsRotation(reason)
		if err != nil {
			return model.SegmentState{}, err
		}
		e.emitStatusChanged()
		return st, nil
	}

	e.acpMu.Lock()
	defer e.acpMu.Unlock()

	seg, err := e.store.GetSegmentState()
	if err != nil {
		return model.SegmentState{}, err
	}

	var freshHandoff string
	if e.acpClient != nil && e.acpClient.Alive() && seg.ACPSessionID != "" && seg.TurnCount > 0 {
		if h, hErr := e.generateHandoffLocked(ctx, seg.ACPSessionID); hErr == nil && strings.TrimSpace(h) != "" {
			freshHandoff = strings.TrimSpace(h)
		}
	}

	// Close old ACP runner; never close managed browser.
	_ = e.closeACPClientLocked()

	updated, err := e.updateSegmentState(func(st *model.SegmentState) {
		if freshHandoff != "" {
			st.HandoffSummary = freshHandoff
		}
		st.ACPSessionID = ""
		st.NeedsRotation = true
		st.RotationReason = reason
	})
	if err != nil {
		return model.SegmentState{}, err
	}

	e.emitStatusChanged()
	return updated, nil
}

func (e *Engine) handleSwitchHarness(reason string) error {
	e.acpMu.Lock()
	defer e.acpMu.Unlock()

	_ = e.closeACPClientLocked()

	if reason == "" {
		reason = "harness_switched"
	}
	_, err := e.updateSegmentState(func(st *model.SegmentState) {
		st.ACPSessionID = ""
		st.NeedsRotation = true
		st.RotationReason = reason
	})
	e.emitStatusChanged()
	return err
}

func (e *Engine) generateHandoffLocked(ctx context.Context, sessionID string) (string, error) {
	if e.acpClient == nil || !e.acpClient.Alive() || strings.TrimSpace(sessionID) == "" {
		return "", errors.New("core: no active session for handoff")
	}

	hCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()

	var buf strings.Builder
	_, err := e.acpClient.Prompt(hCtx, sessionID, persona.BuildHandoffPrompt(), func(ev model.TurnEvent) {
		if ev.Type == model.TurnEventTextDelta {
			buf.WriteString(ev.Text)
		}
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func (e *Engine) startACPClientLocked(ctx context.Context, cfg model.AppConfig) (acpclient.SessionRunner, error) {
	if _, err := acpclient.ResolveProfileWithCustom(cfg.Harness, cfg.CustomAgents); err != nil {
		return nil, err
	}

	e.setAgentStarting(true)
	defer e.setAgentStarting(false)

	ipc := e.IPCInfo()
	client := e.newACPClient()
	err := client.Start(ctx, acpclient.StartOptions{
		CWD:          cfg.WorkspaceDir,
		Config:       cfg.Harness,
		CustomAgents: cfg.CustomAgents,
		DoroAddr:     ipc.Addr,
		DoroToken:    ipc.Token,
		DoroHome:     cfg.DataDir,
		DoroBinDir:   e.doroBinDir,
	})
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	e.acpClient = client
	e.turnMu.Lock()
	e.activeClient = client
	e.turnMu.Unlock()
	e.emitStatusChanged()
	return client, nil
}

func (e *Engine) closeACPClientLocked() error {
	client := e.acpClient
	e.acpClient = nil

	e.turnMu.Lock()
	e.activeClient = nil
	e.activeSessionID = ""
	e.turnMu.Unlock()

	if client == nil {
		return nil
	}
	return client.Close()
}

func (e *Engine) cancelCurrentTurn() {
	e.turnMu.RLock()
	cancelFn := e.turnCancel
	client := e.activeClient
	sid := e.activeSessionID
	e.turnMu.RUnlock()

	if cancelFn != nil {
		cancelFn()
	}
	if client != nil && sid != "" && client.Alive() {
		cCtx, cancel := context.WithTimeout(context.Background(), cancelCallTimeout)
		_ = client.Cancel(cCtx, sid)
		cancel()
	}
}

func (e *Engine) setBusyState(busy bool) {
	e.turnMu.Lock()
	e.busy = busy
	e.turnMu.Unlock()
	e.emitStatusChanged()
}

func (e *Engine) setAgentStarting(starting bool) {
	e.turnMu.Lock()
	e.agentStarting = starting
	e.turnMu.Unlock()
	e.emitStatusChanged()
}

func (e *Engine) setActiveTurn(sessionID string, cancel context.CancelFunc) {
	e.turnMu.Lock()
	e.activeSessionID = sessionID
	e.turnCancel = cancel
	e.turnMu.Unlock()
}

func (e *Engine) clearActiveTurn() {
	e.turnMu.Lock()
	e.activeSessionID = ""
	e.turnCancel = nil
	e.turnMu.Unlock()
}

func (e *Engine) recentMessagesExcluding(limit int, excludeMsgID string) []model.HistoryMessage {
	if limit <= 0 {
		limit = defaultRecentTurns
	}
	msgs, err := e.history.Recent(limit + 1)
	if err != nil || len(msgs) == 0 {
		return nil
	}
	filtered := make([]model.HistoryMessage, 0, len(msgs))
	for _, m := range msgs {
		if excludeMsgID != "" && m.ID == excludeMsgID {
			continue
		}
		filtered = append(filtered, m)
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered
}

func (e *Engine) clearPendingAgreementNotes(expected string) {
	e.dreamMu.Lock()
	defer e.dreamMu.Unlock()

	st, err := e.store.GetDreamState()
	if err != nil {
		return
	}
	if strings.TrimSpace(st.PendingAgreementNotes) == expected {
		st.PendingAgreementNotes = ""
		_ = e.store.SaveDreamState(st)
	}
}

func formatToolSummary(tools []string) string {
	if len(tools) == 0 {
		return ""
	}
	summary := "tools: " + strings.Join(tools, ", ")
	summary = strings.ReplaceAll(summary, "\r", " ")
	summary = strings.ReplaceAll(summary, "\n", " ")
	runes := []rune(summary)
	if len(runes) > maxSummaryLength {
		summary = string(runes[:maxSummaryLength-3]) + "..."
	}
	return summary
}
