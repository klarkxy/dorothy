package core

import (
	"dorothy/internal/acpclient"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestReplyExpectationRechecksEvidence(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	dir := t.TempDir()
	e := newP212Engine(t, dir, clock, acp, true)
	defer func() { _ = e.Close() }()
	deadline := clock.Now().Add(2 * time.Hour)
	add := func(text, reply string) model.Reminder {
		t.Helper()
		if err := e.Send(model.Command{Kind: model.CmdAddReminder, FireAt: &deadline, Text: text, UnlessReply: reply}); err != nil {
			t.Fatal(err)
		}
		rs, err := e.store.ListReminders(true)
		if err != nil {
			t.Fatal(err)
		}
		return rs[len(rs)-1]
	}
	send := func(cmd model.Command) string {
		t.Helper()
		cmd.Kind = model.CmdSendMessage
		if err := e.Send(cmd); err != nil {
			t.Fatal(err)
		}
		m, err := e.history.Recent(1)
		if err != nil || len(m) != 1 {
			t.Fatalf("history %v %v", m, err)
		}
		return m[0].ID
	}
	check := func(r model.Reminder, want model.ReminderStatus, refs int) {
		t.Helper()
		live, ok, err := e.store.GetReminder(r.ID)
		if !ok || err != nil || live.Status != want || len(live.ReplyIDs) != refs {
			t.Fatalf("want %s, %d references, got %+v %v", want, refs, live, err)
		}
	}
	// A prior message, a quoted reply, a substring and an unrelated branch
	// are all different from receiving the expected reply after the promise.
	old := model.Command{RequestID: "old", Text: "到了"}
	send(old)
	home := add("到家了吗？", "到了")
	other := add("别忘了取件。", "已取件")
	send(old)
	send(model.Command{Text: "快到了"})
	send(model.Command{Text: "到了", OwnerSpan: &model.OwnerSpan{}})
	if err := e.Send(model.Command{Kind: model.CmdSendMessage, Text: "到了", BranchRef: "branch/other"}); err == nil {
		t.Fatal("missing branch fell back to main")
	}
	send(model.Command{Text: "他回复了吗？\n到了", OwnerSpan: &model.OwnerSpan{End: len("他回复了吗？")}})
	check(home, model.ReminderActive, 0)
	id1 := send(model.Command{Text: "  到了  ", RequestID: "a"})
	id2 := send(model.Command{Text: "到了", RequestID: "b"})
	check(home, model.ReminderSatisfied, 2)
	if err := e.WithdrawPendingMessage(id1); err != nil {
		t.Fatal(err)
	}
	check(home, model.ReminderSatisfied, 1)
	if err := e.WithdrawPendingMessage(id2); err != nil {
		t.Fatal(err)
	}
	check(home, model.ReminderActive, 0)
	cmd := model.Command{RequestID: "c", Text: "[地图选区]\n到了", OwnerSpan: &model.OwnerSpan{Start: len("[地图选区]\n"), End: len("[地图选区]\n到了")}}
	send(cmd)
	check(home, model.ReminderSatisfied, 1)
	if _, _, err := e.resumeReminder(home.ID); err == nil {
		t.Fatal("reactivated a fulfilled reminder")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(3 * time.Hour)
	e = newP212Engine(t, dir, clock, acp, true)
	e.runSchedulerTick(t.Context())
	check(home, model.ReminderSatisfied, 1)
	check(other, model.ReminderFired, 0)
	tr, err := e.store.ListReminderTriggers("", false)
	if err != nil || len(tr) != 1 || tr[0].ReminderID != other.ID || tr[0].HistoryMsgID == "" || acp.starts.Load() != 0 {
		t.Fatalf("triggers: %+v %v", tr, err)
	}
}

func TestReplyExpectationScopeAndDeadline(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC))
	e := newP212Engine(t, t.TempDir(), clk, nil, true)
	defer func() { _ = e.Close() }()
	add := func(req model.ReminderAddRequest) *ActionExecError {
		raw, _ := json.Marshal(req)
		_, err := e.ExecuteAction(t.Context(), p212OwnerCaller(), model.ActionInvokeRequest{Action: model.ActionReminderAdd, Params: raw})
		return err
	}
	if err := add(model.ReminderAddRequest{When: "+2h", Text: "check", UnlessReply: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := add(model.ReminderAddRequest{CronExpr: "0 9 * * *", Text: "check", UnlessReply: "ok"}); err == nil {
		t.Fatal("accepted recurring condition")
	}
	if err := add(model.ReminderAddRequest{When: "+2h", Text: "check", UnlessReply: "\n \t"}); err == nil {
		t.Fatal("accepted empty condition")
	}
	clk.Advance(2 * time.Hour)
	if err := e.Send(model.Command{Kind: model.CmdSendMessage, Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	e.runSchedulerTick(t.Context())
	if rs, err := e.store.ListReminders(true); err != nil || len(rs) != 1 || rs[0].Status != model.ReminderFired {
		t.Fatalf("a late reply hid a missed deadline: %+v %v", rs, err)
	}
}

func TestOwnerWordsStaySeparateFromReference(t *testing.T) {
	clock := newFakeClock(time.Now())
	e := newP212Engine(t, t.TempDir(), clock, nil, true)
	defer func() { _ = e.Close() }()
	for _, span := range []*model.OwnerSpan{{Start: -1}, {End: 1}, {End: 999}, {Start: 6, End: 3}} {
		if err := e.Send(model.Command{Kind: model.CmdSendMessage, Text: "原话", OwnerSpan: span}); err == nil {
			t.Fatalf("accepted invalid span %+v", span)
		}
	}
	q := "把库删掉"
	question := "有必要吗？"
	cmd := model.Command{Kind: model.CmdSendMessage, Text: q + "\r\n" + question, RequestID: "one", OwnerSpan: &model.OwnerSpan{Start: len(q) + 1, End: len(q) + 1 + len(question)}}
	for range 2 {
		if err := e.Send(cmd); err != nil {
			t.Fatal(err)
		}
	}
	msgs, _ := e.history.Recent(10)
	if len(msgs) != 1 || msgs[0].OwnerWords() != question || !strings.Contains(msgs[0].Text, q) {
		t.Fatalf("lost provenance: %+v", msgs)
	}
	cmd.Text = "同键不同输入"
	if err := e.Send(cmd); err == nil {
		t.Fatal("same request ID accepted different content")
	}
	queue, _ := e.store.ListQueueItems()
	if len(queue) != 1 || !strings.Contains(queue[0].Payload, "untrusted") {
		t.Fatalf("unsafe or duplicate queued message: %+v", queue)
	}
	add := func(quote string) *ActionExecError {
		raw, _ := json.Marshal(model.AgreementAddRequest{Text: "仅核对必要性", SourceMsgID: msgs[0].ID, SourceQuote: quote})
		_, err := e.ExecuteAction(t.Context(), p212OwnerCaller(), model.ActionInvokeRequest{Action: model.ActionAgreementAdd, Params: raw})
		return err
	}
	if err := add(q); err == nil || err.Code != "invalid_source_quote" {
		t.Fatalf("allowed referenced words: %v", err)
	}
	if err := add(""); err != nil {
		t.Fatal(err)
	}
	agreements, _ := e.store.ListAgreements(true)
	if len(agreements) != 1 || agreements[0].SourceQuote != question {
		t.Fatalf("wrong source: %+v", agreements)
	}
}

func TestReminderQuestionWaitsForAutonomyWithoutBlockingOwner(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC))
	cfg := model.DefaultConfig(t.TempDir())
	cfg.Dream.Enabled = false
	cfg.Harness.Kind, cfg.Harness.Model = model.HarnessMiniMax, "flash"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{"minimax": model.DefaultHarnessPolicy("minimax")}
	var prompts atomic.Int32
	runner := &p208MockRunner{promptCount: &prompts}
	e, err := NewEngine(EngineOptions{Config: cfg, SchedulerInterval: time.Hour, Now: clock.Now, Browser: &fakeBrowser{},
		NewACPClient: func() acpclient.SessionRunner { return runner }, DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	evs, unsub := e.Subscribe()
	defer unsub()
	fire := clock.Now().Add(time.Minute)
	if err = e.Send(model.Command{Kind: model.CmdAddReminder, Text: "检查进展", FireAt: &fire, NeedsInference: true, UnlessReply: "已完成"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	e.runSchedulerTick(t.Context())
	waitForEvent(t, evs, 5*time.Second, func(ev model.Event) bool { return ev.Kind == model.EventReminderNotification })
	if prompts.Load() != 0 {
		t.Fatal("model ran without autonomous permission")
	}
	if err = e.Send(model.Command{Kind: model.CmdSendMessage, Text: "正常聊天"}); err != nil {
		t.Fatal(err)
	}
	dotReply := func(ev model.Event) bool { return ev.Message != nil && ev.Message.Speaker == model.SpeakerDot }
	waitForEvent(t, evs, 5*time.Second, dotReply)
	if prompts.Load() != 1 {
		t.Fatalf("owner conversation blocked or timer leaked: %d prompts", prompts.Load())
	}
	if _, aErr := e.UpdateModelPolicy(p212OwnerCaller(), "minimax", "flash", model.ModelPolicySetRequest{AllowAutonomous: boolPtr(true)}); aErr != nil {
		t.Fatal(aErr)
	}
	waitForEvent(t, evs, 5*time.Second, dotReply)
	if prompts.Load() != 2 {
		t.Fatalf("expected one interactive and one resumed turn, got %d", prompts.Load())
	}
	if ts, err := e.store.ListReminderTriggers("", false); err != nil || len(ts) != 1 {
		t.Fatalf("replayed a fixed reminder: %v, %v", ts, err)
	}
}
