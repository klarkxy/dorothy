package core

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestLifeLoopRoutesBoundBranchWithoutBlockingMain(t *testing.T) {
	dir := t.TempDir()
	clock := newP303Clock(time.Now())
	spec := newP303DriverSpec(true, true)
	release := make(chan struct{})
	started := spec.setAction("PRIVATE_PROJECT", p303PromptAction{blockCh: release, replyText: "branch reply"})
	spec.setAction("MAIN_REQUEST", p303PromptAction{replyText: "main reply"})
	e := startP303Engine(t, filepath.Join(dir, "data"), filepath.Join(dir, "main"), spec, clock, DefaultConcurrencyConfig())
	defer e.Close()
	task := delegateP303Task(t, e, filepath.Join(dir, "task"), "life-a", "isolated")
	events, unsub := e.Subscribe()
	defer unsub()
	send := func(cmd model.Command) {
		t.Helper()
		if err := e.Send(cmd); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []model.Command{
		{Kind: model.CmdSendMessage, BranchRef: "task/missing", Text: "missing"},
		{Kind: model.CmdSendMessage, BranchRef: task.Segment.Ref, WorkspaceID: "wrong", Text: "wrong"},
		{Kind: model.CmdSendMessage, BranchRef: "dream", Text: "wrong"},
		{Kind: model.CmdSendMessage, TaskID: task.Task.ID, BranchRef: "main", Text: "conflict"},
		{Kind: model.CmdSendMessage, TaskID: "missing", Text: "missing"},
	} {
		if err := e.Send(cmd); err == nil {
			t.Fatalf("accepted invalid target %+v", cmd)
		}
	}
	branch := model.Command{Kind: model.CmdSendMessage, TaskID: task.Task.ID, Addressed: true, Text: "PRIVATE_PROJECT\nquoted text", OwnerSpan: &model.OwnerSpan{End: len("PRIVATE_PROJECT")}, RequestID: "branch-1"}
	send(branch)
	send(branch)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		q, _ := e.store.ListQueueItems()
		t.Fatalf("branch never started: %+v", q)
	}
	send(model.Command{Kind: model.CmdSendMessage, BranchRef: task.Segment.Ref, Text: "SECOND_PROJECT"})
	send(model.Command{Kind: model.CmdSendMessage, Text: "MAIN_REQUEST"})
	main := waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool {
		return ev.Message != nil && ev.Message.Speaker == model.SpeakerDot && ev.Message.Text == "main reply"
	})
	if main.SegmentID == task.Segment.SegmentID || spec.countContaining("SECOND_PROJECT") != 0 {
		t.Fatal("wrong main target or lost per-branch FIFO")
	}
	close(release)
	answer := waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool {
		return ev.Message != nil && ev.Message.Text == "branch reply"
	})
	if answer.SegmentID != task.Segment.SegmentID || answer.BranchRef != task.Segment.Ref || answer.Message.AnchorMasterMsgID == "" {
		t.Fatalf("wrong branch reply %+v", answer)
	}
	waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool {
		return ev.Message != nil && ev.Message.Speaker == model.SpeakerDot && ev.SegmentID == task.Segment.SegmentID
	})
	stored, found, err := e.segDocs.GetMessageByID(answer.Message.AnchorMasterMsgID)
	if err != nil || !found || stored.OwnerWords() != "PRIVATE_PROJECT" {
		t.Fatalf("lost branch owner span %+v %v", stored, err)
	}
	if spec.countContaining("PRIVATE_PROJECT") != 1 || spec.countContaining("SECOND_PROJECT") != 1 {
		t.Fatal("duplicate delivery or leaked prompt")
	}
	history, err := e.history.Recent(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range history {
		if strings.Contains(m.Text, "_PROJECT") || m.Text == "branch reply" {
			t.Fatal("project text in main history")
		}
	}
}

func TestLifeLoopRecoversOnlyUnansweredBranchInputs(t *testing.T) {
	dir := t.TempDir()
	clock := newP303Clock(time.Now())
	spec := newP303DriverSpec(true, true)
	data, main := filepath.Join(dir, "data"), filepath.Join(dir, "main")
	e := startP303Engine(t, data, main, spec, clock, DefaultConcurrencyConfig())
	defer func() { _ = e.Close() }()
	task := delegateP303Task(t, e, filepath.Join(dir, "task"), "life-b", "recovery")
	node := *task.Segment
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// Keep the inference workers stopped while preparing the interrupted queue.
	e = newP212Engine(t, data, newFakeClock(clock.Now()), nil, true)
	// Simulate a crash after both claims, with only one durable answer.
	for _, text := range []string{"ALREADY_ANSWERED", "STILL_PENDING"} {
		msg, err := e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{Speaker: model.SpeakerMaster, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.enqueueMasterMessage(msg, text, "", node.Ref); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := e.store.ClaimNextMatching(isBranchItem); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		if text == "ALREADY_ANSWERED" {
			if _, err := e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{Speaker: model.SpeakerDot, Text: "done", AnchorMasterMsgID: msg.ID}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	entered := spec.setAction("STILL_PENDING", p303PromptAction{})
	e = startP303Engine(t, data, main, spec, clock, DefaultConcurrencyConfig())
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		q, _ := e.store.ListQueueItems()
		t.Fatalf("missing pending turn: %+v", q)
	}
	if spec.countContaining("ALREADY_ANSWERED") != 0 {
		t.Fatal("replayed confirmed branch reply")
	}
}

func TestLifeLoopChildCompletionWakesOnlyItsParent(t *testing.T) {
	dir := t.TempDir()
	clock := newP303Clock(time.Now())
	spec := newP303DriverSpec(true, true)
	e := startP303Engine(t, filepath.Join(dir, "data"), filepath.Join(dir, "main"), spec, clock, DefaultConcurrencyConfig())
	defer e.Close()
	owner := delegateP303Task(t, e, filepath.Join(dir, "parent"), "life-parent", "waiter")
	e.SetWaitTicketAutoResume(false)
	req := model.WaitTicketRegisterRequest{TaskID: owner.Task.ID, SegmentID: owner.Segment.SegmentID, TargetKind: model.WaitTargetChildTask, TargetRef: "life-child",
		DeadlineAt: clock.Now().Add(time.Hour), Condition: model.WaitWakeupCondition{ExpectedStatus: "completed"}, ResumePromptTemplate: "CHILD_FINISHED"}
	result, err := e.RegisterAndYieldWait(t.Context(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	child := model.ManagedTask{ID: req.TargetRef, ParentTaskID: "different", Workspace: result.Ticket.WorkspaceID, Status: "completed"}
	check := func(want int) {
		t.Helper()
		got, ok, err := e.GetWaitTicket(result.Ticket.TicketID)
		if err != nil || !ok || int(got.WakeupCount) != want {
			t.Fatalf("ticket=%+v err=%v", got, err)
		}
	}
	e.broadcastTaskChanged(e.RegisterTask(child))
	check(0)
	child.ParentTaskID = owner.Task.ID
	child.NeedsVerification = true
	e.broadcastTaskChanged(e.RegisterTask(child))
	check(0)
	child.NeedsVerification = false
	child = e.RegisterTask(child)
	e.broadcastTaskChanged(child)
	e.broadcastTaskChanged(child)
	check(1)
	if spec.totalPrompts.Load() != 0 {
		t.Fatal("disabled auto resume invoked agent")
	}
	resumed, err := e.ResumeWaitTicket(t.Context(), result.Ticket.TicketID)
	if err != nil || !resumed.ExecutedTurn || resumed.ResumeSegmentID != owner.Segment.SegmentID || spec.countContaining("CHILD_FINISHED") != 1 {
		t.Fatalf("unexpected parent resume %+v %v", resumed, err)
	}
}

func TestLifeLoopSubscriptionAndSourceBoundary(t *testing.T) {
	clock := newFakeClock(time.Now())
	e := newP212Engine(t, t.TempDir(), clock, nil, true)
	defer e.Close()
	owner := p212OwnerCaller()
	grant, err := e.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{Basis: "inbox notification", Workspace: "proj-alpha", AllowedActions: []model.ActionName{model.ActionTaskList}, AllowNotify: true})
	if err != nil {
		t.Fatal(err)
	}
	subscribe := func(source string) string {
		t.Helper()
		rule, err := e.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
			Name: "inbox " + source, Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "message.received", Source: source},
			Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master", AllowedActions: []model.ActionName{model.ActionTaskList}},
			Plan:  p212FailureSummaryPlan("proj-alpha"), Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "inbox"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); err != nil {
			t.Fatal(err)
		}
		return rule.ID
	}
	exact, legacy := subscribe("life"), subscribe("")
	if _, err := e.DispatchReflexEvent(t.Context(), owner, model.ReflexEvent{Kind: "message.received", Source: "life"}); err == nil {
		t.Fatal("forged internal observation")
	}
	events, release := e.Subscribe()
	defer release()
	cmd := model.Command{Kind: model.CmdSendMessage, Text: "private never in event", WorkspaceID: "proj-alpha", RequestID: "once"}
	for range 2 {
		if err := e.Send(cmd); err != nil {
			t.Fatal(err)
		}
	}
	waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool { return ev.Kind == model.EventReflexNotification })
	runs, _ := e.ListReflexRuleRuns(owner, exact)
	others, _ := e.ListReflexRuleRuns(owner, legacy)
	if len(runs) != 1 || len(others) != 0 || runs[0].ModelCalls != 0 {
		t.Fatalf("unexpected runs: %+v %+v", runs, others)
	}
	items, _ := e.store.ListQueueItems()
	var facts int
	for _, it := range items {
		if it.Kind == model.QueueLifeFact {
			facts++
			if strings.Contains(it.Payload, "private never") {
				t.Fatal("private text leaked into fact")
			}
		}
	}
	if facts != 1 {
		t.Fatalf("expected one fact, got %d", facts)
	}
}

func TestLifeLoopCancelAndWithdrawBoundTurn(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		name := "cancel"
		if withdraw {
			name = "withdraw"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			clock := newP303Clock(time.Now())
			spec := newP303DriverSpec(true, true)
			run := spec.setAction("SLOW_TURN", p303PromptAction{blockCh: make(chan struct{})})
			spec.setAction("AFTER_CANCEL", p303PromptAction{replyText: "next reply"})
			e := startP303Engine(t, filepath.Join(dir, "data"), filepath.Join(dir, "main"), spec, clock, DefaultConcurrencyConfig())
			defer e.Close()
			task := delegateP303Task(t, e, filepath.Join(dir, "task"), "cancel-me", "interrupt")
			events, unsub := e.Subscribe()
			defer unsub()
			if err := e.Send(model.Command{Kind: model.CmdSendMessage, TaskID: task.Task.ID, Text: "SLOW_TURN"}); err != nil {
				t.Fatal(err)
			}
			msg := waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool { return ev.Message != nil && ev.Message.Text == "SLOW_TURN" })
			select {
			case <-run:
			case <-time.After(5 * time.Second):
				t.Fatal("no branch turn")
			}
			if err := e.Send(model.Command{Kind: model.CmdSendMessage, TaskID: task.Task.ID, Text: "AFTER_CANCEL"}); err != nil {
				t.Fatal(err)
			}
			cmd := model.Command{Kind: model.CmdCancelTurn, TaskID: task.Task.ID}
			if withdraw {
				cmd = model.Command{Kind: model.CmdWithdrawMessage, TargetID: msg.Message.ID}
			}
			if err := e.Send(cmd); err != nil {
				t.Fatal(err)
			}
			next := waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool { return ev.Message != nil && ev.Message.Speaker == model.SpeakerDot })
			if next.SegmentID != task.Segment.SegmentID || next.Message.Text != "next reply" {
				t.Fatalf("late or misrouted reply: %+v", next)
			}
		})
	}
}
