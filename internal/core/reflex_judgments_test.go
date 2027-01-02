package core

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/model"
)

type reviewWatch struct {
	*Engine
	dir     string
	clock   *p212Clock
	fixture *p402ReplayMCPFixture
	owner   model.CallerIdentity
	rule    model.ReflexRule
	acp     *p212CountingACPFactory
}

func newReviewWatch(t *testing.T, edit func(*model.PRTrackingSpec)) *reviewWatch {
	t.Helper()
	w := &reviewWatch{dir: t.TempDir(), clock: newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)), owner: p212OwnerCaller(), fixture: newP402ReplayMCPFixture("gh-watched"), acp: &p212CountingACPFactory{}}
	w.Engine = newP402ModelFreeEngine(t, w.dir, w.clock, w.acp)
	t.Cleanup(func() { _ = w.Close() })
	registerP402ReadOnlyMCP(t, w.Engine, w.owner, "gh-watched", "work", w.fixture)
	spec := model.PRTrackingSpec{Workspace: "work", Repo: "team/project", PRNumber: 7, InitialHeadSHA: "sha1", RequiredReviewers: []string{"alice"}, RequiredChecks: []string{"test"}, Connection: "gh-watched", Operation: "pr-view", SimulatedReplay: true}
	if edit != nil {
		edit(&spec)
	}
	_, rule, err := w.CreatePRTrackingRule(w.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	_, w.rule, err = w.EnablePRTrackingRule(w.owner, rule.ID, "watch")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func review(id, body string) map[string]any {
	return map[string]any{"id": id, "author": map[string]any{"login": "alice"}, "state": "COMMENTED", "commit": map[string]any{"oid": "sha1"}, "body": body}
}
func (w *reviewWatch) snapshot(reviews ...any) map[string]any {
	return map[string]any{"object_ref": "pr:team/project#7", "repo": "team/project", "number": 7, "head_sha": "sha1", "state": "OPEN", "reviews": reviews, "checks": map[string]any{"test": "passed"}}
}
func (w *reviewWatch) poll(t *testing.T) model.PRTrackingEventOutcome {
	t.Helper()
	w.clock.Advance(time.Second)
	out, err := w.PollPRTrackingRule(context.Background(), w.owner, w.rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func (w *reviewWatch) judgments(t *testing.T, n int) []model.ReflexPendingJudgment {
	t.Helper()
	js, err := w.ListReflexPendingJudgments(w.owner, w.rule.ID)
	if err != nil || len(js) != n {
		t.Fatalf("want %d questions, got %+v err %v", n, js, err)
	}
	return js
}

func TestReviewWatchContinuity(t *testing.T) {
	w := newReviewWatch(t, nil)
	a, b := review("a", "检查重试是否重复发送。"), review("b", "这一处命名合适吗？")
	other := review("other", "unrelated")
	other["author"] = map[string]any{"login": "other"}
	stale := review("old", "stale")
	stale["commit"] = map[string]any{"oid": "sha0"}
	unbound := review("wrong", "unbound")
	delete(unbound, "commit")
	w.fixture.SetPayload(w.snapshot(a, b, other, stale, unbound, a))
	first := w.poll(t)
	if first.Outcome != "needs_model" || len(first.PendingJudgmentIDs) != 2 || first.NotificationSent || first.Deduplicated {
		t.Fatalf("first read: %+v", first)
	}
	js := w.judgments(t, 2)
	for i, j := range js {
		if j.ID != first.PendingJudgmentIDs[i] || j.HeadSHA != "sha1" || j.Reviewer != "alice" || j.Question == "" || !strings.Contains(j.AmbiguousContent, "untrusted") {
			t.Fatalf("missing review binding: %+v", j)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w.Engine = newP402ModelFreeEngine(t, w.dir, w.clock, w.acp)
	w.fixture.Attach(w.Engine)
	again := w.poll(t)
	if !again.Deduplicated || !slices.Equal(again.PendingJudgmentIDs, first.PendingJudgmentIDs) {
		t.Fatalf("redelivery after restart: %+v", again)
	}
	if _, err := w.ResolveReflexJudgment(model.CallerIdentity{Kind: model.CallerLocalCLI}, js[0].ID, "approved"); err == nil {
		t.Fatal("unprivileged resolution")
	}
	for range 2 {
		if _, err := w.ResolveReflexJudgment(w.owner, js[0].ID, "已检查，原设计足够。"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.ResolveReflexJudgment(w.owner, js[0].ID, "other"); err == nil || err.Code != "judgment_conflict" {
		t.Fatalf("answer overwritten: %v", err)
	}
	if out := w.poll(t); len(out.PendingJudgmentIDs) != 1 || out.PendingJudgmentID != js[1].ID {
		t.Fatalf("settled question came back: %+v", out)
	}
	if _, err := w.ResolveReflexJudgment(w.owner, js[1].ID, "approved"); err != nil {
		t.Fatal(err)
	}
	if out := w.poll(t); out.NotificationSent || out.Outcome != "watching" || out.PendingJudgmentID != "" {
		t.Fatalf("interpretation treated as approval: %+v", out)
	}
	// An edit should yield a new question without revisiting the unchanged one.
	b["body"] = "命名会误导调用者。"
	w.fixture.SetPayload(w.snapshot(a, b))
	edited := w.poll(t)
	if edited.PendingJudgmentID == "" || slices.Contains(first.PendingJudgmentIDs, edited.PendingJudgmentID) {
		t.Fatalf("edited review: %+v", edited)
	}
	b["body"] = "更正：这里还有一个兼容性问题。"
	w.fixture.SetPayload(w.snapshot(a, b))
	w.poll(t)
	if j := w.judgments(t, 4)[2]; j.Status != model.ReflexJudgmentCancelled || j.CancelReason != "evidence_revised" {
		t.Fatalf("stale evidence: %+v", j)
	}
	approved := review("accept", "")
	approved["state"] = "APPROVED"
	w.fixture.SetPayload(w.snapshot(a, b, approved))
	if out := w.poll(t); !out.NotificationSent || out.PendingJudgmentID != "" {
		t.Fatalf("formal approval was ignored: %+v", out)
	}
	if out := w.poll(t); out.NotificationSent {
		t.Fatalf("duplicate notification: %+v", out)
	}
	if j := w.judgments(t, 4)[3]; j.Status != model.ReflexJudgmentCancelled || j.CancelReason != "review_approved" {
		t.Fatalf("obsolete judgment: %+v", j)
	}
	if w.acp.starts.Load() != 0 || w.acp.prompts.Load() != 0 || w.fixture.writeCalls.Load() != 0 {
		t.Fatal("unexpected model or write")
	}
}

func TestReviewWatchTrialAndRedelivery(t *testing.T) {
	w := newReviewWatch(t, nil)
	ev := model.ReflexEvent{Kind: "pr.comment", Workspace: "work", EventID: "review-123", TargetID: "pr:team/project#7", Data: map[string]any{"head_sha": "sha1", "reviewer": "alice", "review_state": "approved", "comment": "大致可以"}}
	calls := w.fixture.readCalls.Load()
	rep, err := w.TestRunReflexRule(t.Context(), w.owner, w.rule.ID, model.ReflexTrialRequest{Samples: []model.ReflexTrialSample{{Event: &ev}}})
	if err != nil || len(rep.SampleResults) != 1 || rep.SampleResults[0].ActualMatch || !rep.SampleResults[0].NeedsModel || rep.SampleResults[0].Question == "" || w.fixture.readCalls.Load() != calls {
		t.Fatalf("trial: %+v err=%v", rep, err)
	}
	w.judgments(t, 0)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			result, err := w.DispatchReflexEvent(t.Context(), w.owner, ev)
			if err != nil || len(result.Runs) != 1 || result.Runs[0].JudgmentID == "" {
				t.Errorf("dispatch: %+v %v", result, err)
			}
		})
	}
	wg.Wait()
	if w.judgments(t, 1)[0].Question != rep.SampleResults[0].Question {
		t.Fatal("preview and execution disagree")
	}
	ev.Data["comment"] = "changed without revision"
	if _, err := w.DispatchReflexEvent(t.Context(), w.owner, ev); err == nil || err.Code != "judgment_conflict" {
		t.Fatalf("same event overwritten: %v", err)
	}
	w.judgments(t, 1)
}

func TestReviewWatchInvalidation(t *testing.T) {
	for _, change := range []string{"head", "closed", "merged", "pause", "revoke", "grant", "update"} {
		t.Run(change, func(t *testing.T) {
			w := newReviewWatch(t, nil)
			w.fixture.SetPayload(w.snapshot(review("a", "需要复核")))
			id := w.poll(t).PendingJudgmentID
			var err *ActionExecError
			switch change {
			case "head":
				snap := w.snapshot()
				snap["head_sha"] = "sha2"
				w.fixture.SetPayload(snap)
				w.poll(t)
			case "closed", "merged":
				snap := w.snapshot()
				snap["state"] = change
				snap["approvals"] = map[string]any{"alice": "approved"}
				w.fixture.SetPayload(snap)
				if out := w.poll(t); out.NotificationSent || out.Outcome != "pr_"+change {
					t.Fatalf("closed PR: %+v", out)
				}
				if out := w.poll(t); out.CapabilityCalls != 0 {
					t.Fatalf("polled closed PR: %+v", out)
				}
			case "pause":
				_, err = w.PauseReflexRule(w.owner, w.rule.ID, "hold")
			case "revoke":
				_, err = w.RevokeReflexRule(w.owner, w.rule.ID, "stop")
			case "grant":
				_, err = w.RevokeReflexGrant(w.owner, w.rule.GrantID, "stop")
			case "update":
				name := "new version"
				_, err = w.UpdateReflexRule(w.owner, w.rule.ID, model.ReflexRuleUpdateRequest{Name: &name, ChangeReason: "revise"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if j := w.judgments(t, 1)[0]; j.Status != model.ReflexJudgmentCancelled || j.CancelReason == "" {
				t.Fatalf("question still live: %+v", j)
			}
			if _, err := w.ResolveReflexJudgment(w.owner, id, "too late"); err == nil {
				t.Fatal("accepted stale answer")
			}
		})
	}
}
