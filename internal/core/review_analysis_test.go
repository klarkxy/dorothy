package core

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func reviewModelChoice(s *model.PRTrackingSpec) {
	s.ReviewAnalysis = &model.PRReviewAnalysis{Harness: model.HarnessMiniMax, Model: "test-flash"}
}

func (w *reviewWatch) restartWithModel(t *testing.T, r *p208MockRunner, allow bool) {
	t.Helper()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := model.DefaultConfig(w.dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind, cfg.Harness.Model = model.HarnessMiniMax, "test-flash"
	policy := model.DefaultHarnessPolicy("minimax")
	policy.DefaultAllowAutonomous = allow
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{"minimax": policy}
	e, err := NewEngine(EngineOptions{Config: cfg, Now: w.clock.Now, SchedulerInterval: time.Hour,
		Browser: &fakeBrowser{}, DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		NewACPClient: func() acpclient.SessionRunner { return r }})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.Engine = e
	w.fixture.Attach(e)
}

func TestReviewAnalysisAuthorizedOnceAfterRestart(t *testing.T) {
	w := newReviewWatch(t, reviewModelChoice)
	w.fixture.SetPayload(w.snapshot(review("a", "请看一下这个逻辑。")))
	w.poll(t)
	var count atomic.Int32
	runner := &p208MockRunner{promptCount: &count,
		onStart: func(opts acpclient.StartOptions) error {
			if !opts.DenyPermissions || !opts.DoroRestricted || opts.DoroAddr != "" || opts.DoroHome != "" || opts.DoroToken != "" {
				t.Error("judgment runner received permissions")
			}
			return nil
		},
		onPrompt: func(ctx context.Context, sid, text string, onEvent func(model.TurnEvent)) (string, error) {
			if !strings.Contains(text, "请看一下这个逻辑。") || !strings.Contains(text, "untrusted") || !strings.Contains(text, "sha1") {
				t.Errorf("unbound question: %q", text)
			}
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "需要核对调用方。"})
			return "end_turn", nil
		},
	}
	w.restartWithModel(t, runner, false)
	w.runReviewAnalyses(t.Context())
	if count.Load() != 0 || w.judgments(t, 1)[0].AttemptID != "" {
		t.Fatal("manual-only model was used")
	}
	if _, err := w.UpdateModelPolicy(w.owner, "minimax", "test-flash", model.ModelPolicySetRequest{AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	w.runReviewAnalyses(t.Context())
	j := w.judgments(t, 1)[0]
	if j.Status != model.ReflexJudgmentResolved || j.AnsweredBy != "model" || j.Answer != "需要核对调用方。" || j.HistoryMsgID == "" || j.AttemptID == "" {
		t.Fatalf("did not resume after grant: %+v", j)
	}
	if msg, found, err := w.history.FindByTriggerID("review-analysis:" + j.ID); err != nil || !found || msg.Speaker != model.SpeakerSystem || !strings.Contains(msg.Text, j.Answer) {
		t.Fatalf("answer not delivered locally: %+v %v", msg, err)
	}
	w.restartWithModel(t, runner, true)
	w.runReviewAnalyses(t.Context())
	if out := w.poll(t); out.PendingJudgmentID != "" || out.NotificationSent {
		t.Fatalf("reply became approval: %+v", out)
	}
	if count.Load() != 1 || w.judgments(t, 1)[0].AttemptID != j.AttemptID {
		t.Fatalf("expected one attempt, got %d", count.Load())
	}
}

func TestReviewAnalysisFailureAndInvalidation(t *testing.T) {
	for _, kind := range []string{"turn_error", "cancelled", "max_tokens", "tool", "wrong_model", "head_changed", "revoked", "owner_answer", "interrupted"} {
		t.Run(kind, func(t *testing.T) {
			w := newReviewWatch(t, reviewModelChoice)
			w.fixture.SetPayload(w.snapshot(review("a", "有意见。")))
			id := w.poll(t).PendingJudgmentID
			var calls atomic.Int32
			runner := &p208MockRunner{promptCount: &calls, onPrompt: func(ctx context.Context, sid, text string, send func(model.TurnEvent)) (string, error) {
				switch kind {
				case "cancelled", "max_tokens":
					send(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "partial answer"})
					return kind, nil
				case "turn_error":
					return "", errors.New("unavailable")
				case "tool":
					send(model.TurnEvent{Type: model.TurnEventToolStart})
				case "head_changed":
					snap := w.snapshot()
					snap["head_sha"] = "sha2"
					w.fixture.SetPayload(snap)
					w.poll(t)
				case "revoked":
					if _, err := w.RevokeReflexGrant(w.owner, w.rule.GrantID, "stop"); err != nil {
						t.Fatal(err)
					}
				case "owner_answer":
					if _, err := w.ResolveReflexJudgment(w.owner, id, "已核对"); err != nil {
						t.Fatal(err)
					}
				}
				send(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "late"})
				return "end_turn", nil
			}}
			if kind == "wrong_model" {
				runner.onNewSession = func(_, _, _ string) (string, acpclient.ProbeResult, error) {
					return "other", acpclient.ProbeResult{CurrentModel: "other"}, nil
				}
			}
			if kind == "interrupted" {
				if _, err := w.store.ClaimReviewAnalysis(id, "interrupted"); err != nil {
					t.Fatal(err)
				}
			}
			w.restartWithModel(t, runner, true)
			w.runReviewAnalyses(t.Context())
			w.reviewPending.Store(true)
			w.runReviewAnalyses(t.Context())
			j := w.judgments(t, 1)[0]
			if j.AnsweredBy == "model" || j.HistoryMsgID != "" || j.Answer == "late" || calls.Load() > 1 {
				t.Fatalf("accepted or replayed %s: %+v", kind, j)
			}
			switch kind {
			case "head_changed", "revoked":
				if j.Status != model.ReflexJudgmentCancelled {
					t.Fatalf("late result: %+v", j)
				}
			case "owner_answer":
				if j.Answer != "已核对" || j.AnsweredBy != "owner" {
					t.Fatalf("lost owner answer: %+v", j)
				}
			default:
				if j.Status != model.ReflexJudgmentPendingModel || j.AnalysisError == "" || (kind == "wrong_model" || kind == "interrupted") && calls.Load() != 0 {
					t.Fatalf("expected parked question: %+v, calls %d", j, calls.Load())
				}
			}
		})
	}
}

func TestReviewWatchCoalescesMissedPolls(t *testing.T) {
	w := newReviewWatch(t, func(s *model.PRTrackingSpec) { s.PollInterval = "30m" })
	w.fixture.SetPayload(w.snapshot())
	tick := func() {
		t.Helper()
		w.checkPRWatches(t.Context(), w.clock.Now())
		deadline := time.Now().Add(5 * time.Second)
		for w.watchingPRs.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if w.watchingPRs.Load() {
			t.Fatal("watch never finished")
		}
	}
	before := w.fixture.readCalls.Load()
	tick()
	tick()
	w.clock.Advance(29 * time.Minute)
	tick()
	if n := w.fixture.readCalls.Load() - before; n != 1 {
		t.Fatalf("unnecessary reads: %d", n)
	}
	w.clock.Advance(4 * time.Hour)
	tick()
	tick()
	if _, err := w.PauseReflexRule(w.owner, w.rule.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	w.clock.Advance(time.Hour)
	tick()
	if n := w.fixture.readCalls.Load() - before; n != 2 {
		t.Fatalf("expected one catch-up and no paused reads: %d", n)
	}
}
