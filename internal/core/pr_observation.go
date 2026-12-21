package core

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
)

// A readback belongs to the one watch that paid for and authorized it. A
// different rule watching the same PR may require different evidence.
func (e *Engine) dispatchPRObservation(ctx context.Context, expected model.ReflexRule, ev model.ReflexEvent) (model.ReflexEventDispatchResult, *ActionExecError) {
	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()
	live, err := e.livePRRule(expected)
	if err != nil {
		return model.ReflexEventDispatchResult{}, err
	}
	return e.dispatchReflexRulesLocked(ctx, ev, []model.ReflexRule{live})
}

func (e *Engine) livePRRule(expected model.ReflexRule) (model.ReflexRule, *ActionExecError) {
	live, found, err := e.store.GetReflexRule(expected.ID)
	if err != nil {
		return live, judgmentError(err)
	}
	now := e.now().UTC()
	if !found || live.Status != model.ReflexRuleEnabled || live.Version != expected.Version || live.GrantID != expected.GrantID ||
		!live.EffectiveFrom.Equal(expected.EffectiveFrom) ||
		(live.ExitCondition.ExpiresAt != nil && !live.ExitCondition.ExpiresAt.IsZero() && !now.Before(*live.ExitCondition.ExpiresAt)) ||
		(live.ExitCondition.MaxFires > 0 && live.FireCount >= live.ExitCondition.MaxFires) {
		return live, &ActionExecError{Status: http.StatusConflict, Code: "rule_inactive", Message: "PR tracking rule changed during verification"}
	}
	grant, _, authErr := e.verifyRuleGrant(live, live.GrantID, now)
	if authErr != nil {
		return live, authErr
	}
	if grant.AllowWrite || live.Condition == nil || live.Condition.Kind != model.ReflexConditionPRReady ||
		!grant.AllowsTarget(model.CanonicalPRTarget(live.Condition.Repo, live.Condition.PRNumber)) {
		return live, &ActionExecError{Status: http.StatusForbidden, Code: "pr_notify_only_violation", Message: "PR tracking requires a valid read-only grant for this PR"}
	}
	return live, nil
}

// Do not save a rule object captured before the external call. In particular
// a late answer must never resurrect an owner-paused watch or an old revision.
func (e *Engine) acceptPRFacts(expected model.ReflexRule, rec *model.PRTrackingRecord, snap model.PRSnapshot, now time.Time) (model.ReflexRule, bool, *ActionExecError) {
	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()
	live, err := e.livePRRule(expected)
	if err != nil {
		return live, false, err
	}
	if !waitStateEqual(expected.WaitState, live.WaitState) || (snap.CommitSeq > 0 && live.WaitState != nil && live.WaitState.CommitSeq > snap.CommitSeq) {
		return live, false, &ActionExecError{Status: http.StatusConflict, Code: "stale_readback", Message: "PR state advanced during readback"}
	}
	prev := currentTrackedSHA(live, *rec)
	changed := prev != "" && snap.HeadSHA != prev
	w := live.WaitState
	if w == nil || changed {
		w = &model.ReflexWaitState{Repo: rec.Repo, PRNumber: rec.PRNumber}
	}
	if snap.CommitSeq > 0 {
		w.CommitSeq = snap.CommitSeq
	}
	w.CurrentHeadSHA, w.LastEventAt = snap.HeadSHA, now
	w.Approvals, w.Checks = snap.Approvals, snap.Checks
	live.WaitState = w
	if live.BlockedReason == "ambiguous_comment_needs_model" || live.BlockedReason == "remote_disconnected" {
		live.BlockedReason, live.BlockedNextStep = "", ""
	}
	if closedPR(snap) {
		live.Status = model.ReflexRuleExpired
		live.BlockedReason = "pr_" + snap.State
		live.BlockedNextStep = ""
	}
	if saveErr := e.store.SaveReflexRule(live); saveErr != nil {
		return live, false, judgmentError(saveErr)
	}
	rec.CurrentHeadSHA, rec.CommitSeq = snap.HeadSHA, w.CommitSeq
	if closedPR(snap) {
		e.emitReflexRuleChanged(&live, nil)
	}
	return live, changed, nil
}

func closedPR(snap model.PRSnapshot) bool {
	return snap.State == "closed" || snap.State == "merged"
}

// Poll IDs describe reads, not the reviews. Prefer the upstream comment ID,
// with a deterministic fallback for sources which omit it. A body edit is a
// fresh question even when the source exposes no updatedAt field.
func observedPRComment(rec model.PRTrackingRecord, sha string, comment model.PRReviewRecord, now time.Time) model.PRTrackingEvent {
	id := comment.ID
	if id == "" {
		id = questionDigest(comment.EvidenceURL, comment.Body, comment.State)
	}
	return model.PRTrackingEvent{
		EventID:  "pr-review:" + questionDigest(rec.Repo, model.CanonicalPRTarget(rec.Repo, rec.PRNumber), sha, comment.Reviewer, id),
		Revision: firstNonEmpty(comment.Revision, questionDigest(comment.Body, comment.State)),
		Kind:     "pr.comment", Repo: rec.Repo, PRNumber: rec.PRNumber, HeadSHA: sha,
		Reviewer: comment.Reviewer, ReviewState: comment.State, Comment: comment.Body,
		EvidenceURL: comment.EvidenceURL, Ambiguous: true, Timestamp: now,
	}
}

func (e *Engine) observePRComments(ctx context.Context, rule model.ReflexRule, rec *model.PRTrackingRecord, snap model.PRSnapshot, now time.Time) (model.PRTrackingEventOutcome, *ActionExecError) {
	var result model.PRTrackingEventOutcome
	for _, comment := range snap.AmbiguousComments {
		if (len(rec.RequiredReviewers) > 0 && !slices.Contains(rec.RequiredReviewers, comment.Reviewer)) ||
			snap.Approvals[comment.Reviewer] == "approved" || strings.TrimSpace(comment.Body) == "" || comment.CommitSHA != snap.HeadSHA {
			continue
		}
		ev := observedPRComment(*rec, snap.HeadSHA, comment, now)
		out, err := e.handlePRAmbiguousCommentEvent(ctx, rule, rec, ev, now, rec.ReviewAnalysis)
		if err != nil {
			return out, err
		}
		if out.PendingJudgmentID == "" {
			continue
		}
		if result.PendingJudgmentID == "" {
			result = out
			continue
		}
		if !slices.Contains(result.PendingJudgmentIDs, out.PendingJudgmentID) {
			result.PendingJudgmentIDs = append(result.PendingJudgmentIDs, out.PendingJudgmentID)
			result.RuleRuns = append(result.RuleRuns, out.RuleRuns...)
			result.Deduplicated = result.Deduplicated && out.Deduplicated
		}
	}
	return result, nil
}
