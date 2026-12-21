package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
)

type clockInput struct {
	at      time.Time
	startup bool
}

type reminderDue struct {
	reminder model.Reminder
	trigger  model.ReminderTrigger
	queueID  string
}

type taskCallback struct {
	task, attempt, segment string
	epoch                  uint64
	callback               AttemptCallback
	result                 AttemptCallbackResult
}

type externalTaskInput struct {
	connection, remoteID string
	event                ExternalTaskEvent
	result               AttemptCallbackResult
}

type handoffInput struct {
	runner         acpclient.SessionRunner
	session        string
	harness        model.HarnessKind
	model, summary string
}

type dreamInput struct {
	sealed bool
	node   model.SegmentNode
	force  bool
	result model.DreamTriggerResponse
}

type rotationInput struct {
	reason string
	force  bool
	state  model.SegmentState
}

type segmentInput struct {
	segment, prompt string
	reply           model.HistoryMessage
}

type waitReceipt struct {
	delivery model.WaitResultDelivery
	result   model.WaitResultDeliveryResponse
}

type waitResume struct {
	id     string
	result model.WaitTicketResumeResult
}

type prInput struct {
	ruleID    string
	webhook   *model.PRTrackingEvent
	scheduled bool
	result    model.PRTrackingEventOutcome
}

type observation struct {
	event  model.ReflexEvent
	watch  *model.ReflexRule
	result model.ReflexEventDispatchResult
}

type authorizedAction struct {
	caller            model.CallerIdentity
	spec              model.ActionSpec
	request           model.ActionInvokeRequest
	target, workspace string
	response          model.ActionInvokeResponse
}

// lifeLoop is the common ingress for authenticated inputs and internal facts.
// The concrete Go type selects a native reflex; a wire event's kind or text
// cannot select a privileged handler. Workers return durable continuations
// here, independently of ingress, so a slow agent never owns the event pump.
// Pointer inputs carry a synchronous receipt back to their originating API.
func (e *Engine) lifeLoop(ctx context.Context, event any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var err error
	switch in := event.(type) {
	case ownerCommand:
		return e.onOwnerCommand(in)
	case *authorizedAction:
		var failure *ActionExecError
		in.response, failure = e.applyAction(ctx, in.caller, in.spec, in.request, in.target, in.workspace)
		if failure != nil {
			return failure
		}
	case clockInput:
		e.onClock(ctx, in)
	case *reminderDue:
		if in.reminder.NeedsInference && !e.standalone {
			return e.queueReminderQuestion(in)
		}
	case *prInput:
		var failure *ActionExecError
		if in.webhook != nil {
			in.result, failure = e.onPRWebhook(ctx, in.ruleID, *in.webhook)
		} else {
			in.result, failure = e.onPRPoll(ctx, in.ruleID, in.scheduled)
		}
		if failure != nil {
			return failure
		}
	case *observation:
		// A readback only belongs to the watch which authorized the read.
		e.reflexRuleSchedMu.Lock()
		defer e.reflexRuleSchedMu.Unlock()
		var failure *ActionExecError
		if in.watch != nil {
			live, checkErr := e.livePRRule(*in.watch)
			if checkErr != nil {
				return checkErr
			}
			in.result, failure = e.dispatchReflexRulesLocked(ctx, in.event, []model.ReflexRule{live})
		} else {
			in.result, failure = e.dispatchReflexEventLocked(ctx, in.event)
		}
		if failure != nil {
			return failure
		}
	case *taskCallback:
		var failure *ActionExecError
		in.result, failure = e.onTaskCallback(in.task, in.attempt, in.segment, in.epoch, in.callback)
		if failure != nil {
			return failure
		}
	case *externalTaskInput:
		var failure *ActionExecError
		in.result, failure = e.onExternalTask(in.connection, in.remoteID, in.event)
		if failure != nil {
			return failure
		}
	case model.ManagedTask:
		e.onTaskChange(ctx, in)
	case lifeFact:
		return e.enqueueLifeFact(in)
	case *waitReceipt:
		in.result, err = e.acceptWaitResult(in.delivery)
	case model.WaitTicket:
		if e.waitTicketMgr().isAutoResume() && in.WakeupCount == 1 &&
			(in.Status == model.WaitTicketStatusFulfilled || in.Status == model.WaitTicketStatusTimedOut) &&
			(in.ResumeStatus == model.WaitResumePending || in.ResumeStatus == model.WaitResumePendingJudgment) {
			e.scheduleWaitResume(in)
		}
	case *waitResume:
		// Re-read the authoritative ticket before resolving its segment or rotated successor.
		in.result, err = e.resumeWait(ctx, in.id)
	case model.ReflexPendingJudgment:
		e.onReviewQuestion(ctx, in)
	case model.QueueItem:
		return e.processQueueItem(ctx, in)
	case *segmentInput:
		in.reply, err = e.runSegmentTurn(ctx, in.segment, in.prompt, "")
	case *dreamInput:
		if in.sealed {
			in.result, in.node, err = e.runSealedDream(ctx)
		} else {
			in.result, err = e.runDream(ctx, in.force)
		}
	case *handoffInput:
		if e.standalone || !e.CanUseModelForHandoff(string(in.harness), in.model) || !in.runner.Alive() {
			return ErrModelPolicyBlocked
		}
		promptCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
		defer cancel()
		var buf strings.Builder
		var stop string
		stop, err = in.runner.Prompt(promptCtx, in.session, persona.BuildHandoffPrompt(), func(ev model.TurnEvent) {
			if ev.Type == model.TurnEventTextDelta {
				buf.WriteString(ev.Text)
			}
		})
		if err == nil && stop == "end_turn" && promptCtx.Err() == nil {
			in.summary = strings.TrimSpace(buf.String())
		}
	case *rotationInput:
		in.state, err = e.rotateNow(ctx, in.reason, in.force)
	default:
		return fmt.Errorf("core: unrecognized life event %T", event)
	}
	return err
}

func (e *Engine) routePR(ctx context.Context, in prInput) (model.PRTrackingEventOutcome, *ActionExecError) {
	err := e.lifeLoop(ctx, &in)
	return in.result, mapContextOrActionError(err)
}

func (e *Engine) observe(ctx context.Context, ev model.ReflexEvent, watch *model.ReflexRule) (model.ReflexEventDispatchResult, *ActionExecError) {
	in := observation{event: ev, watch: watch}
	if err := e.lifeLoop(ctx, &in); err != nil {
		return in.result, mapContextOrActionError(err)
	}
	return in.result, nil
}

func (e *Engine) onClock(ctx context.Context, tick clockInput) {
	if ctx.Err() != nil {
		return
	}
	now := tick.at
	e.checkDueReminders(ctx, now)
	e.checkDueReflexRules(ctx, now)
	if tick.startup {
		if _, err := e.ReconcileWaitTicketsOnStartup(ctx); err != nil {
			e.emitError("recover wait tickets: " + err.Error())
		} else {
			// Finish recovery of in-flight claims before a child can start a new resume.
			e.reconcileChildWaits(ctx, "")
		}
		return
	}
	e.checkDueWaitTickets(ctx, now)
	e.checkPRWatches(ctx, now)
	if e.caps != nil {
		e.caps.ProcessDueWaitPolls(ctx, now)
	}
	if !e.standalone {
		e.checkReviewAnalyses(ctx)
		e.reapIdleAgent(now)
		e.checkPeriodicDream(now)
	}
}

func (e *Engine) queueReminderQuestion(in *reminderDue) error {
	tr := in.trigger
	qItem, newlyEnqueued, qErr := e.store.EnqueueReminderFollowUpIdempotent(
		tr.ReminderID,
		tr.ID,
		reminderFiredPayload{
			ReminderID:  tr.ReminderID,
			TriggerID:   tr.ID,
			ScheduledAt: tr.ScheduledAt.UTC(),
			Text:        tr.ReminderText,
		},
		e.currentSegmentID(),
		e.driverEpoch.Load(),
	)
	if qErr != nil {
		// Leave trigger unconfirmed so a transient queue error never silently drops follow-up.
		return qErr
	}
	in.queueID = qItem.ID
	if newlyEnqueued {
		e.signalTurn()
	}
	return nil
}

func (e *Engine) onReviewQuestion(ctx context.Context, j model.ReflexPendingJudgment) {
	if j.Analysis == nil {
		return
	}
	if j.Status == model.ReflexJudgmentResolved && j.AnsweredBy == "model" && j.HistoryMsgID == "" {
		e.publishReviewAnswer(j)
		return
	}
	if j.Status != model.ReflexJudgmentPendingModel || j.AttemptID != "" {
		return
	}
	if !e.analysisPermitted(j) {
		// A policy or driver change or a fresh observation will wake us.
		return
	}
	lease, err := e.Concurrency().AcquireTurnSlot(ctx, TurnAcquireRequest{
		SlotClass: TurnSlotBackground, SegmentID: "review:" + j.ID, RefID: j.ID,
		EventSource: "pr.review", Harness: j.Analysis.Harness,
	})
	if err != nil {
		e.reviewPending.Store(true)
		return
	}
	e.analyzeReview(ctx, j, lease)
}

// The same decision selects both the worker and the eventual destination.
// In particular neither the caller's wakeup role nor a missing target can
// turn a background continuation into a foreground prompt.
type queueReaction uint8

const (
	rejectUnknown queueReaction = iota
	runControl
	matchRules
	runMain
	runBranch
	runFollowUp
	runDreamPass
	runHandoff
)

func queuedReflex(item model.QueueItem) queueReaction {
	switch item.Kind {
	case model.QueueMasterMessage:
		if model.NormalizeBranchRef(item.BranchRef) != "main" {
			return runBranch
		}
		return runMain
	case model.QueueReminderFired:
		return runFollowUp
	case model.QueueDreamTick:
		return runDreamPass
	case model.QueueRotateSegment:
		var p rotateSegmentPayload
		if json.Unmarshal([]byte(item.Payload), &p) == nil && !p.Force {
			return runControl
		}
		return runHandoff
	case model.QueueSystemEvent:
		return runControl
	case model.QueueLifeFact:
		return matchRules
	default:
		return rejectUnknown
	}
}

// The caller owns the session lock and can always fall back to a checkpoint.
func (e *Engine) warmHandoff(ctx context.Context, runner acpclient.SessionRunner, session string, harness model.HarnessKind, modelID string) string {
	in := handoffInput{runner: runner, session: session, harness: harness, model: modelID}
	if err := e.lifeLoop(ctx, &in); err != nil {
		return ""
	}
	return in.summary
}
