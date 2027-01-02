package core

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dorothy/internal/model"
)

func nextPRPoll(rec model.PRTrackingRecord) time.Time {
	interval, err := time.ParseDuration(rec.PollInterval)
	if err != nil || interval < time.Second || rec.VerificationState == model.PRVerifyFinished {
		return time.Time{}
	}
	if rec.BackoffAttempts >= rec.BackoffPolicy.Normalize().MaxAttempts {
		return time.Time{}
	}
	if rec.NextRetryAt != nil && !rec.NextRetryAt.IsZero() {
		return *rec.NextRetryAt
	}
	if rec.LastCheckedAt != nil {
		return rec.LastCheckedAt.Add(interval)
	}
	return rec.CreatedAt
}

// Keep slow external reads off the scheduler goroutine. One bounded pass owns
// the watches until it finishes. Manual and timed reads use the same per-rule
// lock and recheck their deadlines after acquiring it.
func (e *Engine) checkPRWatches(ctx context.Context, now time.Time) {
	if ctx.Err() != nil || !e.watchingPRs.CompareAndSwap(false, true) {
		return
	}
	watches, err := e.store.ListScheduledPRWatches()
	if err != nil {
		e.watchingPRs.Store(false)
		e.emitError("load PR watches: " + err.Error())
		return
	}
	var ids []string
	for _, rec := range watches {
		if due := nextPRPoll(rec); !due.IsZero() && !due.After(now) {
			ids = append(ids, rec.RuleID)
		}
	}
	if len(ids) == 0 {
		e.watchingPRs.Store(false)
		return
	}
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.closed || !e.started {
		e.watchingPRs.Store(false)
		return
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.watchingPRs.Store(false)
			e.checkReviewAnalyses(ctx)
		}()
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			_, err := e.pollPRWatch(ctx, id, true)
			if err != nil && err.Code == "storage_error" {
				e.emitError("read PR watch " + id + ": " + err.Message)
			}
		}
	}()
}

// The caller cannot request new permissions through this route. It creates a
// draft using an existing, explicitly registered CLI/MCP operation. The owner
// must still enable the rule and can pause/revoke it like any other reflex.
func (e *Engine) registerPRWatchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/reflex/pr", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var spec model.PRTrackingSpec
		if err := decodeIPCJSON(r, &spec); err != nil {
			writeIPCError(w, 400, "invalid_json", err.Error())
			return
		}
		rec, _, err := e.CreatePRTrackingRule(caller, spec)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		writeIPCJSON(w, http.StatusCreated, rec)
	}))
	mux.HandleFunc("GET /v1/reflex/pr/{id}", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if authErr := e.requireReflexOwner(caller, "pr_tracking.show"); authErr != nil {
			writeIPCError(w, authErr.Status, authErr.Code, authErr.Message)
			return
		}
		id := r.PathValue("id")
		rec, found, err := e.GetPRTrackingRecord(id)
		if err != nil {
			writeIPCError(w, 500, "storage_error", err.Error())
			return
		}
		if !found {
			writeIPCError(w, 404, "not_found", "PR watch not found")
			return
		}
		rule, execErr := e.GetReflexRule(caller, id)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		out := map[string]any{"watch": rec, "rule_status": rule.Status}
		if rule.Status == model.ReflexRuleEnabled {
			if due := nextPRPoll(rec); !due.IsZero() {
				out["next_poll_at"] = due
			}
		}
		writeIPCJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("POST /v1/reflex/pr/{id}/poll", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		res, err := e.PollPRTrackingRule(r.Context(), caller, r.PathValue("id"))
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, res)
	}))
}

func validatePRWatch(spec model.PRTrackingSpec) *ActionExecError {
	if interval := strings.TrimSpace(spec.PollInterval); interval != "" {
		if d, err := time.ParseDuration(interval); err != nil || d < time.Second {
			return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_interval", Message: "poll_interval must be a duration of at least 1s"}
		}
	}
	if spec.ReviewAnalysis != nil {
		choice := spec.ReviewAnalysis
		if strings.TrimSpace(string(choice.Harness)) == "" || strings.TrimSpace(choice.Model) == "" || strings.EqualFold(strings.TrimSpace(choice.Model), "default") || len(normalizeNonEmptyStrings(spec.RequiredReviewers)) == 0 || (spec.EscalateAmbiguous != nil && !*spec.EscalateAmbiguous) {
			return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_review_analysis", Message: "review analysis needs a specific harness, model, reviewers and enabled escalation"}
		}
	}
	if len(spec.Input) > 0 {
		if repo, ok := spec.Input["repo"]; ok && !strings.EqualFold(strings.TrimSpace(fmt.Sprint(repo)), strings.TrimSpace(spec.Repo)) {
			return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_pr_target", Message: "input.repo differs from the watched PR"}
		}
		if _, ok := spec.Input["pr_number"]; ok {
			if n, valid := parsePositiveIntField(spec.Input, "pr_number"); !valid || n != spec.PRNumber {
				return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_pr_target", Message: "input.pr_number differs from the watched PR"}
			}
		}
	}
	return nil
}
