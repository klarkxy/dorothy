package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

// Only trusted command ingress can produce this input. External observations
// can provide evidence to a rule, never acquire the owner's identity.
type ownerCommand struct {
	caller  model.CallerIdentity
	command model.Command
}

func (e *Engine) onOwnerCommand(in ownerCommand) error {
	cmd := in.command
	switch cmd.Kind {
	case model.CmdSendMessage:
		return e.acceptOwnerMessage(cmd)
	case model.CmdSteerSegment:
		// A steering chip pins the segment selected at click time. It must never
		// become an ordinary main message, even when the branch has rotated.
		text := model.NormalizeMessageLines(cmd.Text)
		if !cmd.OwnerSpan.ValidFor(text) || strings.TrimSpace(text) == "" {
			return errors.New("core: invalid steering message")
		}
		if strings.TrimSpace(cmd.TargetID) == "" {
			return errors.New("core: steering requires the selected segment")
		}
		node, br, err := e.store.ResolveSegmentOrRef(cmd.TargetID)
		if err != nil {
			return err
		}
		if node.SegmentID != cmd.TargetID || br.Archived || (br.Ref == "main" && (!node.Background || node.SegmentID == br.HeadSegmentID)) ||
			(cmd.BranchRef != "" && model.NormalizeBranchRef(cmd.BranchRef) != br.Ref) ||
			(cmd.TaskID != "" && cmd.TaskID != node.TaskID) || (cmd.WorkspaceID != "" && cmd.WorkspaceID != node.WorkspaceID) {
			return errors.New("core: steering target is no longer available")
		}
		if br.Ref != "main" {
			target, err := e.ownerTarget(model.Command{BranchRef: br.Ref, TaskID: node.TaskID, WorkspaceID: node.WorkspaceID})
			if err != nil {
				return err
			}
			if target.HeadSegmentID != node.SegmentID {
				return errors.New("core: steering target changed")
			}
		}
		msg := model.HistoryMessage{Speaker: model.SpeakerMaster, Text: text, OwnerSpan: cmd.OwnerSpan}
		_, failure := e.SteerSegment(context.Background(), in.caller, model.SegmentSteerRequest{
			TargetSegmentID: node.SegmentID, Text: persona.MessageForReasoning(msg), ExpectedVersion: cmd.ExpectedVersion,
		})
		if failure != nil {
			return failure
		}
		return nil
	case model.CmdRotateSegment:
		reason := strings.TrimSpace(cmd.Reason)
		if reason == "" {
			reason = "manual_rotate"
		}
		if _, err := e.markNeedsRotation(reason); err != nil {
			return err
		}
		if err := e.enqueueRotateSegment(reason, true); err != nil {
			return err
		}
		e.emitStatusChanged()
		return nil

	case model.CmdTriggerDream:
		if err := e.enqueueDreamTick(true); err != nil {
			return err
		}
		e.emitStatusChanged()
		return nil

	default:
		return e.applyControl(in.caller, cmd)
	}
}

// Main follows the current conversation across rotation. Other branches bind
// to a specific head. Never redirect a missing or stale target to main.
func (e *Engine) ownerTarget(cmd model.Command) (model.BranchRefState, error) {
	ref := model.NormalizeBranchRef(cmd.BranchRef)
	var task model.ManagedTask
	if id := strings.TrimSpace(cmd.TaskID); id != "" {
		var ok bool
		var err error
		task, ok, err = e.store.GetTask(id)
		if err != nil {
			return model.BranchRefState{}, err
		}
		if !ok || task.Cancelling || task.Status == "completed" || task.Status == "cancelled" || task.SegmentID == "" || task.BranchRef == "" {
			return model.BranchRefState{}, fmt.Errorf("core: no active segment for task %q", id)
		}
		taskRef := model.NormalizeBranchRef(task.BranchRef)
		if taskRef == "main" || (strings.TrimSpace(cmd.BranchRef) != "" && ref != taskRef) {
			return model.BranchRefState{}, fmt.Errorf("core: conflicting branch for task %q", id)
		}
		ref = taskRef
	}
	br, ok, err := e.store.GetBranch(ref)
	if err != nil {
		return br, err
	}
	if ref == "main" {
		br.Ref = ref
		if br.HeadSegmentID == "" {
			br.HeadSegmentID = e.currentSegmentID()
		}
		return br, nil
	}
	if !ok || br.Archived || br.ReadOnly || br.HeadSegmentID == "" || br.Ref != ref {
		return br, fmt.Errorf("core: unknown branch %q", ref)
	}
	node, _, err := e.store.ResolveSegmentOrRef(br.HeadSegmentID)
	if err != nil {
		return br, err
	}
	if task.ID != "" && (node.TaskID != task.ID || task.SegmentID != node.SegmentID || task.Workspace != node.WorkspaceID) {
		return br, fmt.Errorf("core: stale target for task %q", task.ID)
	}
	if node.IsTerminal() {
		return br, storage.ErrSegmentSealed
	}
	if node.Status == model.SegmentStatusPaused || node.Ref != ref ||
		(node.Role != model.SegmentRoleBranch && node.Role != model.SegmentRoleTask) {
		return br, fmt.Errorf("core: branch %q cannot receive owner messages", ref)
	}
	if ws := strings.TrimSpace(cmd.WorkspaceID); ws != "" && node.WorkspaceID != ws {
		return br, fmt.Errorf("core: branch %q is outside workspace %q", ref, ws)
	}
	br.WorkspaceID = node.WorkspaceID
	return br, nil
}

func (e *Engine) acceptOwnerMessage(cmd model.Command) error {
	cmd.Text = model.NormalizeMessageLines(cmd.Text)
	if !cmd.OwnerSpan.ValidFor(cmd.Text) {
		return errors.New("core: invalid owner text range")
	}
	text := strings.TrimSpace(cmd.Text)
	if text == "" {
		return errors.New("core: message text must not be empty")
	}
	cmdID := strings.TrimSpace(cmd.ID)
	if cmdID != "" {
		e.sendDedupMu.Lock()
		defer e.sendDedupMu.Unlock()
		if existingMsgID, ok, err := e.store.GetCommandDedup(cmdID); err == nil && ok && existingMsgID != "" {
			return nil
		}
	}
	target, err := e.ownerTarget(cmd)
	if err != nil {
		return err
	}
	branchRef, segID := target.Ref, target.HeadSegmentID
	if !cmd.Addressed && !e.standalone && branchRef == "main" && segID != "" && e.getSegmentTurnPhase(segID) == model.TurnPhaseConstructing {
		if id, preempted := e.tryPreemptMainForegroundForMaster(segID, cmd.Text); preempted && id != "" {
			segID = id
		}
	}
	msg := model.HistoryMessage{Speaker: model.SpeakerMaster, Text: cmd.Text, SegmentID: segID, OwnerSpan: cmd.OwnerSpan}
	if branchRef == "main" {
		msg, err = e.history.AppendMessage(msg)
	} else {
		// Keep task input out of the main wakeup history and dream context.
		node, _, resolveErr := e.store.ResolveSegmentOrRef(segID)
		if resolveErr != nil {
			return resolveErr
		}
		msg, err = e.segDocs.AppendSegmentMessage(node, msg)
		cmd.WorkspaceID = target.WorkspaceID
	}
	if err != nil {
		return fmt.Errorf("core: append master message: %w", err)
	}
	changed, err := e.enqueueMasterMessage(msg, persona.MessageForReasoning(msg), cmdID, branchRef, strings.TrimSpace(cmd.WorkspaceID))
	if err != nil {
		return fmt.Errorf("core: enqueue master message: %w", err)
	}
	if ws := strings.TrimSpace(cmd.WorkspaceID); ws != "" {
		e.TagMessageWorkspace(msg.ID, ws)
	}
	e.broadcast(model.Event{
		Kind:        model.EventMessageAdded,
		Timestamp:   e.now().UTC(),
		BranchRef:   branchRef,
		SegmentID:   segID,
		WorkspaceID: strings.TrimSpace(cmd.WorkspaceID),
		Message:     &msg,
	})
	for _, rem := range changed {
		e.emitReminderChanged(&rem)
	}
	if branchRef == "main" {
		e.signalTurn()
	} else {
		e.signalBranches()
	}
	e.recordLifeFact(context.Background(), "message.received", msg.ID, cmd.WorkspaceID, branchRef, segID)
	e.emitStatusChanged()
	return nil
}

func isBranchItem(item model.QueueItem) bool {
	return queuedReflex(item) == runBranch
}

func (e *Engine) signalBranches() {
	select {
	case e.wakeBranches <- struct{}{}:
	default:
	}
}

// One in-flight turn per branch. The existing concurrency manager owns the
// actual model budget. A busy project cannot block another project or main.
func (e *Engine) branchWorkerLoop(ctx context.Context) {
	active := make(map[string]bool)
	done := make(chan string)
	for ctx.Err() == nil {
		item, ok, err := e.store.ClaimBranchTurn(func(it model.QueueItem) bool {
			return isBranchItem(it) && !active[it.BranchRef]
		})
		if err != nil {
			e.emitError("claim branch turn: " + err.Error())
		}
		if ok {
			active[item.BranchRef] = true
			e.wg.Add(1)
			go func(it model.QueueItem) {
				defer e.wg.Done()
				seq, seqErr := storage.ParseQueueSeq(it.ID)
				runErr := e.lifeLoop(ctx, it)
				if isWaitingDriverError(runErr) {
					_, _ = e.store.ParkPendingMatching(func(q model.QueueItem) bool { return isBranchItem(q) && q.BranchRef == it.BranchRef }, runErr.Error())
				}
				e.finalizeQueueItem(ctx, seq, seqErr, runErr)
				select {
				case done <- it.BranchRef:
				case <-ctx.Done():
				}
			}(item)
			continue
		}
		select {
		case ref := <-done:
			delete(active, ref)
		case <-e.wakeBranches:
		case <-ctx.Done():
			return
		}
	}
}

type branchDelivery struct {
	segment string
	cancel  context.CancelFunc
}

func (e *Engine) cancelBranchDelivery(segment string) {
	e.branchCancels.Range(func(_, value any) bool {
		d := value.(branchDelivery)
		if d.segment == segment {
			d.cancel()
			return false
		}
		return true
	})
}

func (e *Engine) deliverBranch(ctx context.Context, item model.QueueItem, prompt string, seq uint64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.branchCancels.Store(item.RefID, branchDelivery{item.SegmentID, cancel})
	defer e.branchCancels.Delete(item.RefID)
	if e.isQueueItemCancelled(seq) {
		return errQueueItemCancelled
	}
	target, err := e.ownerTarget(model.Command{BranchRef: item.BranchRef})
	if err != nil {
		return err
	}
	if target.HeadSegmentID != item.SegmentID || item.SegmentID == "" || item.RefID == "" {
		return fmt.Errorf("core: branch %q changed before delivery", item.BranchRef)
	}
	_, err = e.runSegmentTurn(ctx, item.SegmentID, prompt, item.RefID)
	if ctx.Err() != nil && err != nil {
		return ctx.Err()
	}
	if e.isQueueItemCancelled(seq) {
		return errQueueItemCancelled
	}
	return err
}

func (e *Engine) resumeBranchDriver(harness string) {
	n, err := e.store.ResumeBranchDriver(harness, e.getConfig().Harness.Kind)
	if err != nil {
		e.emitError(err.Error())
		return
	}
	if n > 0 {
		e.signalBranches()
	}
}
