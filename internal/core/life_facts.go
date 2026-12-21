package core

import (
	"context"
	"encoding/json"
	"fmt"

	"dorothy/internal/model"
)

const lifeSource = "life"

// Only committed domain changes enter the feedback path. Never replay UI
// broadcasts, token deltas or the contents of a private conversation.
type lifeFact struct {
	Event    model.ReflexEvent
	Versions map[string]int
}

func (e *Engine) recordLifeFact(kind, id, workspace, branch, target string) {
	if e.store == nil || id == "" {
		return
	}
	in := lifeFact{Event: model.ReflexEvent{
		Source: lifeSource, Kind: kind, EventID: kind + ":" + id, Timestamp: e.now().UTC(),
		TargetID: target, Workspace: workspace, Data: map[string]any{"branch": branch, "ref": id},
	}}
	if err := e.lifeLoop(context.Background(), in); err != nil {
		e.emitError("record life event: " + err.Error())
	}
}

// Queue only explicitly subscribed facts. A rule added, changed or revoked
// while the event is pending must never inherit the original subscription.
func (e *Engine) enqueueLifeFact(in lifeFact) error {
	rules, err := e.store.EnabledEventReflexRules()
	if err != nil {
		return err
	}
	in.Versions = make(map[string]int)
	for _, rule := range rules {
		if eventMatchesRuleTrigger(rule, in.Event) {
			in.Versions[rule.ID] = rule.Version
		}
	}
	if len(in.Versions) == 0 {
		return nil
	}
	if _, err = e.store.Enqueue(model.QueueLifeFact, in); err != nil {
		return err
	}
	select {
	case e.wakeFacts <- struct{}{}:
	default:
	}
	return nil
}

func (e *Engine) matchLifeFact(ctx context.Context, item model.QueueItem) error {
	var in lifeFact
	if err := json.Unmarshal([]byte(item.Payload), &in); err != nil {
		return err
	}
	if in.Event.Source != lifeSource || in.Event.EventID == "" {
		return fmt.Errorf("core: invalid life event")
	}
	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()
	rules, err := e.store.EnabledEventReflexRules()
	if err != nil {
		return err
	}
	selected := rules[:0]
	for _, r := range rules {
		if v, ok := in.Versions[r.ID]; ok && v == r.Version {
			selected = append(selected, r)
		}
	}
	if _, failure := e.dispatchReflexRulesLocked(ctx, in.Event, selected); failure != nil {
		return failure
	}
	return nil
}

func (e *Engine) onTaskChange(ctx context.Context, task model.ManagedTask) {
	e.publishTaskChange(task)
	if task.Status == "completed" && !task.NeedsVerification && e.store != nil {
		if task.ParentTaskID != "" {
			e.reconcileChildWaits(ctx, task.ID)
		}
		e.recordLifeFact("task.completed", fmt.Sprintf("%s@%d", task.ID, task.Version), task.Workspace, task.BranchRef, task.ID)
	}
}

// Re-read both sides on registration, delivery and restart. Only a verified
// child can wake its own waiting parent. The ticket store arbitrates races
// with timeout, withdrawal, duplicate completion and manual receipts.
func (e *Engine) reconcileChildWaits(ctx context.Context, childID string) {
	waits, err := e.store.ListWaitTickets(model.WaitTicketFilter{
		TargetKey: model.CanonicalWaitTargetKey(model.WaitTargetChildTask, childID, ""),
		Statuses:  []model.WaitTicketStatus{model.WaitTicketStatusArmed},
	})
	if err != nil {
		e.emitError("read child waits: " + err.Error())
		return
	}
	for _, w := range waits {
		if w.TargetKind == model.WaitTargetChildTask {
			e.matchCompletedChild(ctx, w)
		}
	}
}

func (e *Engine) matchCompletedChild(ctx context.Context, w model.WaitTicket) *model.WaitTicket {
	if w.TaskID == "" || w.TargetRef == "" || w.TaskID == w.TargetRef || w.TargetKey != model.CanonicalWaitTargetKey(model.WaitTargetChildTask, w.TargetRef, "") {
		return nil
	}
	child, ok, err := e.store.GetTask(w.TargetRef)
	if err != nil {
		e.emitError("read waited child: " + err.Error())
		return nil
	}
	if !ok || child.ParentTaskID != w.TaskID || child.Status != "completed" || child.NeedsVerification || child.Workspace != w.WorkspaceID {
		return nil
	}
	version := fmt.Sprintf("v%d", child.Version)
	if w.ExpectedTargetVersion != "" && w.ExpectedTargetVersion != version {
		return nil
	}
	result, err := e.DeliverWaitResult(ctx, model.WaitResultDelivery{
		TicketID: w.TicketID, TargetKind: w.TargetKind, TargetRef: child.ID, TargetVersion: version, Source: lifeSource,
		ReceiptID: "child:" + child.ID + ":" + version + ":" + w.TicketID, Status: "completed",
		Summary: "Child task completed", Fields: map[string]string{"task_id": child.ID, "attempt_id": child.ActiveAttemptID},
	})
	if err != nil {
		e.emitError("deliver child result: " + err.Error())
		return nil
	}
	if result.TriggeredWakeup {
		return result.Ticket
	}
	return nil
}
