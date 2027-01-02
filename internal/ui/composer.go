package ui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dorothy/internal/model"
)

// Compare the original inputs, then replay the exact previously submitted
// bytes. Re-rendering an external attachment creates a different fence nonce.
type composerRetry struct {
	digest [sha256.Size]byte
	cmd    model.Command
}

type desktopComposerPlan struct {
	cmd         model.Command
	bridge      CoreBridge
	kanban      *KanbanApp
	frozenRef   *KanbanTaskRef
	text        string
	attachments []ComposerAttachment
	quote       *ViewSelectionRef
	steeringID  string
	proposal    *DeepViewDraftProposal
}

func isKanbanDirectCancelIntent(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	// Questions (e.g. "取消这个任务？", "cancel this task?") must never trigger direct cancellation.
	if strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "？") {
		return false
	}
	norm := strings.ToLower(strings.TrimRight(trimmed, "。.!！"))
	switch norm {
	case "/cancel",
		"取消", "取消任务", "取消这个任务", "取消当前任务", "取消选中任务", "取消该任务", "取消它",
		"停止这个任务", "停止当前任务", "终止这个任务", "终止当前任务",
		"cancel", "cancel task", "cancel this task", "cancel selected task", "cancel current task", "cancel it":
		return true
	}
	return false
}

// prepareDesktopSubmit freezes any active Kanban card selection at submit time
// (V2-20, V2-23) and routes explicit cancellation of the selected Kanban task
// onto Core's immediate control path (V2-16) instead of queueing behind a busy
// model turn. Must be called without holding s.mu.
func (s *State) prepareDesktopSubmit(text string) desktopComposerPlan {
	trimmed := strings.TrimSpace(text)

	s.mu.Lock()
	if s.activeOverlay != OverlayNone || s.composerSending {
		s.mu.Unlock()
		return desktopComposerPlan{}
	}
	kb := s.kanban
	sb := s.sidebar
	hasAttachments := len(s.attachments) > 0
	steering := s.steeringForkID != ""
	reqID := "desktop-submit-" + rand.Text()
	s.mu.Unlock()

	var (
		kanbanRefTag string
		frozenCancel *KanbanTaskRef
	)
	if !steering && kb != nil && sb != nil && trimmed != "" {
		sbSnap := sb.Snapshot()
		if sbSnap.ActiveAppID == kb.AppID() {
			dlv := kb.Deliverables()
			if !hasAttachments && sbSnap.PendingDraftQuote == nil && kb.SelectedTaskID() != "" && isKanbanDirectCancelIntent(trimmed) {
				if ref, err := kb.FreezeSelectedTaskRef(reqID); err == nil && ref != nil {
					frozenCancel = ref
				}
			} else if sbSnap.PendingDraftQuote == nil && dlv != nil && dlv.IsDeliverablesSubViewActive() && dlv.ActiveDiffSessionID() != "" {
				if diffRef, err := dlv.FreezeDiffRef(reqID, dlv.ActiveDiffSessionID(), "", ""); err == nil && diffRef != nil {
					if qCtx, qErr := dlv.ResolveDiffQuestion(diffRef.RequestID, trimmed); qErr == nil && qCtx.Ref != nil {
						kanbanRefTag = qCtx.Ref.LightweightSummary()
					}
					dlv.ReleaseDiffRef(diffRef.RequestID)
				}
			} else if sbSnap.PendingDraftQuote == nil && kb.SelectedTaskID() != "" {
				if ref, err := kb.FreezeSelectedTaskRef(reqID); err == nil && ref != nil {
					if qCtx, qErr := kb.ResolveQueryRef(ref.RequestID); qErr == nil && qCtx.Ref != nil {
						kanbanRefTag = qCtx.Ref.LightweightSummary()
					}
					kb.ReleaseQueryRef(ref.RequestID)
				}
			}
		}
	}

	s.mu.Lock()
	if s.activeOverlay != OverlayNone || s.composerSending {
		s.mu.Unlock()
		if frozenCancel != nil {
			kb.ReleaseQueryRef(frozenCancel.RequestID)
		}
		return desktopComposerPlan{}
	}

	plan := desktopComposerPlan{bridge: s.bridge, text: text, proposal: s.pendingDeepViewDraft}
	if sb != nil {
		plan.quote = sb.validDraftQuote()
	}
	if frozenCancel != nil {
		if len(s.attachments) != 0 || plan.quote != nil || s.steeringForkID != "" {
			s.mu.Unlock()
			kb.ReleaseQueryRef(frozenCancel.RequestID)
			return desktopComposerPlan{}
		}
		plan.kanban, plan.frozenRef = kb, frozenCancel
	} else {
		prefix := ""
		cmd := model.Command{Kind: model.CmdSendMessage}
		if ref := model.NormalizeBranchRef(s.activeBranchRef); ref != "main" {
			cmd.BranchRef = ref
		}
		composed := s.composeOutgoingMessageLocked(text)
		if strings.TrimSpace(s.steeringForkID) != "" {
			plan.steeringID = s.steeringForkID
			target := s.steeringTarget
			cmd.Kind = model.CmdSteerSegment
			cmd.BranchRef = target.BranchRef
			cmd.TaskID = target.TaskID
			cmd.TargetID = target.SegmentID
		}
		if plan.quote != nil {
			prefix = plan.quote.FormatQuote() + "\n\n" + prefix
		} else if kanbanRefTag != "" {
			prefix = kanbanRefTag + "\n\n" + prefix
		}
		if composed == "" && prefix == "" {
			s.mu.Unlock()
			return desktopComposerPlan{}
		}
		stable, _ := json.Marshal([]any{cmd, plan.steeringID, trimmed, prefix, plan.quote, s.attachments})
		digest := sha256.Sum256(stable)
		if s.composerRetry.cmd.RequestID != "" && s.composerRetry.digest == digest {
			plan.cmd = s.composerRetry.cmd
		} else {
			body := model.NormalizeMessageLines(strings.TrimSpace(prefix + composed))
			cmd.Text, cmd.RequestID = body, reqID
			plan.cmd = cmd
			if prefix != "" || len(s.attachments) > 0 {
				start := len(model.NormalizeMessageLines(prefix))
				if trimmed == "" {
					start = 0
				}
				plan.cmd.OwnerSpan = &model.OwnerSpan{Start: start, End: start + len(model.NormalizeMessageLines(trimmed))}
			}
			s.composerRetry = composerRetry{digest: digest, cmd: plan.cmd}
		}
		plan.attachments = slices.Clone(s.attachments)
	}
	s.composerSending = true
	s.mu.Unlock()
	return plan
}

// Only consume the content Core acknowledged. The desktop remains editable
// while a remote send is in flight and a new selection must not be discarded.
func (s *State) finishDesktopSubmit(plan desktopComposerPlan, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.composerSending = false
	if err != nil {
		s.composerError = fmt.Sprintf("发送未确认，草稿已保留。%v", err)
		var remoteErr *RemoteBridgeError
		if errors.As(err, &remoteErr) && remoteErr.Code == "owner_capability_required" {
			s.composerError = "草稿已保留。发送消息需要主人权限，请在设置了 DOROTHY_OWNER_TOKEN 的终端启动桌面。"
		}
		s.errorBanner = s.composerError
		return false
	}
	if s.composerError != "" && s.errorBanner == s.composerError {
		s.errorBanner = ""
	}
	s.composerError = ""
	s.composerRetry = composerRetry{}
	clearText := s.chatInput == plan.text
	if clearText {
		s.chatInput = ""
	}
	if s.pendingDeepViewDraft == plan.proposal {
		s.pendingDeepViewDraft = nil
	}
	s.dismissedWelcome = true
	if plan.frozenRef != nil {
		return clearText
	}
	if plan.quote != nil {
		s.sidebar.consumeDraftQuote(plan.quote)
	}
	if plan.steeringID != "" && s.steeringForkID == plan.steeringID && s.steeringTarget.SegmentID == plan.cmd.TargetID {
		s.steeringTarget = BackgroundForkItem{}
		s.steeringForkID = ""
		s.steeringForkTitle = ""
	}
	if len(plan.attachments) > 0 {
		s.attachments = slices.DeleteFunc(s.attachments, func(a ComposerAttachment) bool {
			return slices.Contains(plan.attachments, a)
		})
	}
	s.chatFollowEnd = true
	s.chatScrollSavedRow = -1
	s.chatList.FollowEnd = true
	s.chatList.ScrollToEnd()
	return clearText
}

func (plan desktopComposerPlan) dispatch() error {
	switch {
	case plan.frozenRef != nil:
		defer plan.kanban.ReleaseQueryRef(plan.frozenRef.RequestID)
		_, err := plan.kanban.CancelTaskFromChat(context.Background(), plan.frozenRef, strings.TrimSpace(plan.text))
		return err
	case plan.bridge == nil:
		return errors.New("未连接到本地 Core")
	default:
		return plan.bridge.Send(plan.cmd)
	}
}

// The native editor owns its bound string on the window thread. Do the
// actual IPC or disk work off-thread, then apply the receipt on that thread.
// Only a synchronous success may clear the current TextKey immediately.
func (s *State) executeDesktopSubmit(text string) bool {
	plan := s.prepareDesktopSubmit(text)
	if plan.cmd.Kind == "" && plan.frozenRef == nil {
		return false
	}
	s.mu.Lock()
	ctrl := s.windowControls
	s.mu.Unlock()
	if ctrl != nil && ctrl.Update != nil {
		go func() {
			err := plan.dispatch()
			ctrl.Update(func() { s.finishDesktopSubmit(plan, err) })
		}()
		return false
	}
	return s.finishDesktopSubmit(plan, plan.dispatch())
}

// SubmitComposerDraft synchronously submits through the same path as Enter
// and the send button. A direct Kanban cancel is handled outside the chat queue.
func (s *State) SubmitComposerDraft(text string) (model.Command, bool, error) {
	plan := s.prepareDesktopSubmit(text)
	if plan.cmd.Kind == "" && plan.frozenRef == nil {
		return model.Command{}, false, nil
	}
	// Snapshot-only views use this API to compose a command for the caller
	// (e.g. the offline diff preview). They have no live transport to await.
	var err error
	if plan.bridge != nil || plan.frozenRef != nil {
		err = plan.dispatch()
	}
	s.finishDesktopSubmit(plan, err)
	return plan.cmd, plan.frozenRef != nil || err == nil, err
}
