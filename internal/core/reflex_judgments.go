package core

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

// Use the same question for the trial and the durable decision. No free text
// from the observation becomes an instruction or an approval.
func reflexQuestion(rule model.ReflexRule, ev model.ReflexEvent) string {
	if rule.Condition != nil && rule.Condition.Kind == model.ReflexConditionPRReady {
		return fmt.Sprintf("%s#%d 的提交 %s 收到审查意见。它指出了什么问题，是否需要跟进，还缺哪些证据？", rule.Condition.Repo, rule.Condition.PRNumber, reviewHead(ev))
	}
	return fmt.Sprintf("这条材料对规则「%s」有什么影响，还需要核实什么？", rule.Name)
}

func reviewHead(ev model.ReflexEvent) string {
	return firstNonEmpty(stringField(ev.Data, "head_sha"), stringField(ev.Data, "commit_sha"))
}

func questionDigest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func judgmentError(err error) *ActionExecError {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "judgment or rule not found"}
	case errors.Is(err, storage.ErrJudgmentConflict):
		return &ActionExecError{Status: http.StatusConflict, Code: "judgment_conflict", Message: err.Error()}
	case errors.Is(err, storage.ErrJudgmentStale):
		return &ActionExecError{Status: http.StatusConflict, Code: "judgment_stale", Message: err.Error()}
	default:
		return &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
}

func (e *Engine) recordReflexQuestion(rule model.ReflexRule, ev model.ReflexEvent) (model.ReflexRuleRun, *ActionExecError) {
	content := firstNonEmpty(ev.AmbiguousReason, stringField(ev.Data, "comment"), stringField(ev.Data, "body"))
	target := strings.TrimSpace(ev.TargetID)
	if rule.Condition != nil && rule.Condition.Kind == model.ReflexConditionPRReady {
		target = model.CanonicalPRTarget(rule.Condition.Repo, rule.Condition.PRNumber)
	}
	data, err := json.Marshal(ev.Data)
	if err != nil {
		return model.ReflexRuleRun{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_evidence", Message: err.Error()}
	}
	key := "question:" + questionDigest(fmt.Sprint(rule.Version), ev.Source, ev.EventID, ev.Revision)
	j := model.ReflexPendingJudgment{
		Analysis: ev.VerifiedAnalysis,
		RuleID:   rule.ID, RuleVersion: rule.Version, GrantID: rule.GrantID, Source: ev.Source,
		EventID: ev.EventID, Revision: ev.Revision, TargetID: target, HeadSHA: reviewHead(ev),
		Reviewer:     strings.TrimSpace(stringField(ev.Data, "reviewer")),
		EvidenceURL:  strings.TrimSpace(stringField(ev.Data, "evidence_url")),
		EvidenceHash: questionDigest(ev.Kind, ev.Workspace, target, content, string(data)),
		Question:     reflexQuestion(rule, ev), AmbiguousContent: content,
		Reason: "ambiguous_comment_needs_model", NextStep: "等待主人澄清或已授权的模型判断，继续核对原条件。",
	}
	// The fence has a fresh random nonce. Hash the original evidence first.
	if ev.Source != "" {
		j.AmbiguousContent = persona.WrapExternalContent(ev.Source, content)
	}
	run, err := e.store.RecordReflexQuestion(model.ReflexRuleRun{
		ID: storage.ReflexRuleEventRunID(rule.ID, key), RuleID: rule.ID, RuleVersion: rule.Version,
		TriggerKind: rule.Trigger.Kind, EventID: ev.EventID, BusinessKey: key,
		Status: model.ReflexRuleRunBlockedNeedsModel, Reason: j.Reason, NextStep: j.NextStep,
		CausalChain: ev.CausalChain, CausalDepth: ev.CausalDepth,
	}, j)
	if err != nil {
		return model.ReflexRuleRun{}, judgmentError(err)
	}
	if !run.Duplicate {
		rule.BlockedReason, rule.BlockedNextStep = run.Reason, run.NextStep
		e.emitReflexRuleChanged(&rule, &run)
	}
	return run, nil
}

type judgmentReply struct {
	Answer string `json:"answer"`
}

func (e *Engine) ResolveReflexJudgment(caller model.CallerIdentity, id, answer string) (model.ReflexPendingJudgment, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexPendingJudgment{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if a := e.requireReflexOwner(caller, "reflex.judgment.resolve"); a != nil {
		return model.ReflexPendingJudgment{}, a
	}
	return e.finishReflexJudgment(strings.TrimSpace(id), "", answer, "owner")
}

func (e *Engine) finishReflexJudgment(id, attempt, answer, actor string) (model.ReflexPendingJudgment, *ActionExecError) {
	answer = strings.TrimSpace(answer)
	if id == "" || answer == "" || len(answer) > 8192 {
		return model.ReflexPendingJudgment{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_answer", Message: "judgment id and a non-empty answer of at most 8192 bytes are required"}
	}
	// Serialize with the watch's final metadata write, using the same lock
	// order as polling. Otherwise an in-flight read can undo resolution.
	if saved, ok, readErr := e.store.GetReflexJudgment(id); readErr == nil && ok {
		unlock := e.acquireReflexRequestLock(prTrackingMetaKey(saved.RuleID))
		defer unlock()
	}
	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()
	j, found, err := e.store.GetReflexJudgment(id)
	if err != nil {
		return model.ReflexPendingJudgment{}, judgmentError(err)
	}
	if !found {
		return model.ReflexPendingJudgment{}, judgmentError(storage.ErrNotFound)
	}
	rule, found, err := e.store.GetReflexRule(j.RuleID)
	if err != nil {
		return model.ReflexPendingJudgment{}, judgmentError(err)
	}
	if !found {
		return model.ReflexPendingJudgment{}, judgmentError(storage.ErrNotFound)
	}
	if j.Status != model.ReflexJudgmentResolved {
		if _, _, authErr := e.verifyRuleGrant(rule, rule.GrantID, e.now().UTC()); authErr != nil {
			return model.ReflexPendingJudgment{}, authErr
		}
	}
	saved, err := e.store.ResolveReflexJudgment(id, attempt, answer, actor)
	if err != nil {
		return model.ReflexPendingJudgment{}, judgmentError(err)
	}
	if j.Status != model.ReflexJudgmentResolved {
		if latest, ok, _ := e.store.GetReflexRule(rule.ID); ok {
			e.emitReflexRuleChanged(&latest, nil)
		}
	}
	return saved, nil
}

func (e *Engine) registerJudgmentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/reflex/judgments/{id}/resolve", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req judgmentReply
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		j, execErr := e.ResolveReflexJudgment(caller, r.PathValue("id"), req.Answer)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, j)
	}))
}

// Trial may read the local task projection. App refresh, MCP, CLI and browser
// calls can observe new external state or use credentials, even on read-only tools.
func localPreviewPlan(plan model.TemporaryReflexRequest) bool {
	for _, step := range plan.Steps {
		if step.ResolvedKind() == model.ReflexStepKindTransform {
			continue
		}
		op, _ := step.ResolvedOp()
		if op != model.ActionTaskList && op != model.ActionTaskGet {
			return false
		}
	}
	return true
}
