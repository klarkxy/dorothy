package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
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
	defer func() { _ = e.Close() }()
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
	send(model.Command{Kind: model.CmdSendMessage, Text: "MAIN_REQUEST", WorkspaceID: "main-workspace"})
	main := waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool {
		return ev.Message != nil && ev.Message.Speaker == model.SpeakerDot && ev.Message.Text == "main reply"
	})
	if main.WorkspaceID != "main-workspace" || main.SegmentID == task.Segment.SegmentID || spec.countContaining("SECOND_PROJECT") != 0 {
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
		if _, err := e.enqueueMasterMessage(msg, text, "", node.Ref, node.WorkspaceID); err != nil {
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
	defer func() { _ = e.Close() }()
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
	defer func() { _ = e.Close() }()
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
			defer func() { _ = e.Close() }()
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

func TestLifeLoopSteerIsBoundAndDeduplicated(t *testing.T) {
	dir := t.TempDir()
	clock := newP303Clock(time.Now())
	spec := newP303DriverSpec(true, true)
	e := startP303Engine(t, filepath.Join(dir, "data"), filepath.Join(dir, "main"), spec, clock, DefaultConcurrencyConfig())
	defer func() { _ = e.Close() }()
	task := delegateP303Task(t, e, filepath.Join(dir, "task"), "life-steer", "guide")
	cmd := model.Command{Kind: model.CmdSteerSegment, TargetID: task.Segment.SegmentID, TaskID: task.Task.ID, BranchRef: task.Segment.Ref, Text: "OWNER\nreference", OwnerSpan: &model.OwnerSpan{End: 5}, RequestID: "steer-1"}
	for range 2 {
		if err := e.Send(cmd); err != nil {
			t.Fatal(err)
		}
	}
	node, _, err := e.store.ResolveSegmentOrRef(cmd.TargetID)
	if err != nil || len(node.SteerQueue) != 1 || !strings.Contains(node.SteerQueue[0].Text, "untrusted") {
		t.Fatalf("steer: %+v %v", node.SteerQueue, err)
	}
	cmd.RequestID = "stale"
	cmd.TaskID = "other"
	if err := e.Send(cmd); err == nil {
		t.Fatal("accepted mismatched task")
	}
	cmd.RequestID = "foreground"
	cmd.TargetID = e.currentSegmentID()
	cmd.TaskID, cmd.BranchRef = "", "main"
	if err := e.Send(cmd); err == nil {
		t.Fatal("background guidance reached foreground")
	}
	q, err := e.store.ListQueueItems()
	if err != nil || len(q) != 0 || spec.totalPrompts.Load() != 0 {
		t.Fatalf("unexpected prompt or queue: %+v %v", q, err)
	}
}

func TestLifeLoopCancelledACPDoesNotCommitPartialReply(t *testing.T) {
	dir := t.TempDir()
	cfg := newP303Config(filepath.Join(dir, "data"), filepath.Join(dir, "main"))
	e, err := NewEngine(EngineOptions{Config: cfg, NewACPClient: func() acpclient.SessionRunner {
		return &p208MockRunner{onPrompt: func(_ context.Context, _, _ string, send func(model.TurnEvent)) (string, error) {
			send(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "partial"})
			return "cancelled", nil
		}}
	}, DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	if err = e.deliverTurn(t.Context(), "master", "", "test", "", 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected result: %v", err)
	}
	msgs, err := e.history.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Speaker == model.SpeakerDot {
			t.Fatalf("committed cancelled text: %v", m)
		}
	}
}

type branchStartRunner struct {
	*p303MockRunner
	start func(context.Context) error
}

func (r *branchStartRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	if err := r.start(ctx); err != nil {
		return err
	}
	return r.p303MockRunner.Start(ctx, opts)
}

func TestLifeLoopStartCancellationAndRecovery(t *testing.T) {
	for _, mode := range []string{"stop", "recover", "completed"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			spec := newP303DriverSpec(true, true)
			cfg := newP303Config(filepath.Join(dir, "data"), filepath.Join(dir, "main"))
			entered, release := make(chan struct{}), make(chan struct{})
			var tries atomic.Int32
			start := func(ctx context.Context) error {
				if tries.Add(1) > 1 {
					return nil
				}
				close(entered)
				if mode == "recover" {
					return errors.New("temporary start failure")
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					return nil
				}
			}
			e, err := NewEngine(EngineOptions{Config: cfg, NewACPClient: func() acpclient.SessionRunner {
				return &branchStartRunner{p303MockRunner: &p303MockRunner{spec: spec}, start: start}
			}, DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil }, SchedulerInterval: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			if err = e.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = e.Close() }()
			task := e.RegisterTask(model.ManagedTask{ID: "delivery", Title: "test", BranchRef: "task/delivery"})
			fork, _, failure := e.ForkSegmentWithGrant(t.Context(), p303OwnerCaller(), model.SegmentForkRequest{
				ParentSegmentID: "main", Role: model.SegmentRoleTask, TaskID: task.ID, BranchRef: task.BranchRef,
			})
			if failure != nil {
				t.Fatal(failure)
			}
			task.SegmentID = fork.Segment.SegmentID
			task.Workspace = fork.Segment.WorkspaceID
			task = e.RegisterTask(task)
			if err := e.Send(model.Command{Kind: model.CmdSendMessage, TaskID: task.ID, Text: "BRANCH_START"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("driver not started")
			}
			waitStatus := func(status model.QueueItemStatus) {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					list, _ := e.store.ListQueueItems()
					for _, it := range list {
						if isBranchItem(it) && it.Status == status {
							return
						}
					}
					time.Sleep(5 * time.Millisecond)
				}
				list, _ := e.store.ListQueueItems()
				t.Fatalf("want %s, got %+v", status, list)
			}
			switch mode {
			case "stop":
				if err := e.Send(model.Command{Kind: model.CmdCancelTurn, TaskID: task.ID}); err != nil {
					t.Fatal(err)
				}
				waitStatus(model.QueueFailed)
				if spec.totalPrompts.Load() != 0 {
					t.Fatal("prompt after stop")
				}
				return
			case "recover":
				waitStatus(model.QueueWaitingDriver)
				e.RecordHarnessAvailability("other", model.AvailabilityAvailable, "")
				waitStatus(model.QueueWaitingDriver)
				if err := e.Send(model.Command{Kind: model.CmdSendMessage, Text: "MAIN_OK"}); err != nil {
					t.Fatal(err)
				}
			case "completed":
				if _, err := e.store.UpdateTaskWithVersion(task.ID, nil, "test", func(task *model.ManagedTask) error { task.Status = "completed"; return nil }); err != nil {
					t.Fatal(err)
				}
				close(release)
			}
			waitStatus(model.QueueDone)
			if spec.countContaining("BRANCH_START") != 1 {
				t.Fatal("incorrect branch prompt count")
			}
		})
	}
}

func TestLifeLoopChildCompletionThroughActions(t *testing.T) {
	for _, action := range []model.ActionName{model.ActionTaskComplete, model.ActionTaskUpdate} {
		t.Run(string(action), func(t *testing.T) {
			dir := t.TempDir()
			e := startP303Engine(t, filepath.Join(dir, "data"), filepath.Join(dir, "main"), newP303DriverSpec(true, true), newP303Clock(time.Now()), DefaultConcurrencyConfig())
			defer func() { _ = e.Close() }()
			parent := delegateP303Task(t, e, filepath.Join(dir, "parent"), "parent", "waiter")
			e.SetWaitTicketAutoResume(false)
			owner := p303OwnerCaller()
			ws := parent.Segment.WorkspaceID
			child := e.RegisterTask(model.ManagedTask{ID: "child", ParentTaskID: parent.Task.ID, Workspace: ws, Title: "child"})
			ticket, err := e.RegisterAndYieldWait(t.Context(), model.WaitTicketRegisterRequest{TaskID: parent.Task.ID, SegmentID: parent.Segment.SegmentID, TargetKind: model.WaitTargetChildTask, TargetRef: child.ID, Condition: model.WaitWakeupCondition{ExpectedStatus: "completed"}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			grant, failure := e.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{Basis: "watch child", Workspace: ws, AllowedActions: []model.ActionName{model.ActionTaskList}, AllowNotify: true})
			if failure != nil {
				t.Fatal(failure)
			}
			rule, failure := e.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
				Name: "child completed", Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.completed", Source: "life"},
				Scope: model.ReflexScopeSpec{Workspace: ws, Recipient: "master", AllowedActions: []model.ActionName{model.ActionTaskList}},
				Plan:  p212FailureSummaryPlan(ws), Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "child"},
			})
			if failure != nil {
				t.Fatal(failure)
			}
			if _, failure = e.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); failure != nil {
				t.Fatal(failure)
			}
			events, unsub := e.Subscribe()
			defer unsub()
			req := model.ActionInvokeRequest{Action: action, TargetID: child.ID, Workspace: ws}
			if action == model.ActionTaskUpdate {
				req.Params = []byte("{\"status\":\"completed\"}")
			}
			for range 2 {
				if _, failure := e.ExecuteAction(t.Context(), owner, req); failure != nil {
					t.Fatal(failure)
				}
			}
			got, ok, err := e.GetWaitTicket(ticket.Ticket.TicketID)
			if err != nil || !ok || got.WakeupCount != 1 || got.Status != model.WaitTicketStatusFulfilled {
				t.Fatalf("ticket: %+v %v", got, err)
			}
			waitForEvent(t, events, 5*time.Second, func(ev model.Event) bool { return ev.Kind == model.EventReflexNotification })
			items, err := e.store.ListQueueItems()
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, item := range items {
				if item.Kind == model.QueueLifeFact {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("got %d completion events", count)
			}
		})
	}
}
