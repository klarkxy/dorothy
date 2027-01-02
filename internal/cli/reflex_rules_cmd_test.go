package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestPersistentReflexCLICommands(t *testing.T) {
	const tok = "cli-p212-owner-tok"
	srv, _ := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/grants":
			var req model.ReflexGrantCreateRequest
			if err := json.Unmarshal(rec.Body, &req); err != nil {
				t.Fatalf("decode grant req: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ReflexAuthGrant{
				ID: "rgrant-0001", Basis: req.Basis, Workspace: req.Workspace, AllowNotify: req.AllowNotify, Status: model.ReflexGrantActive,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/candidates":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ReflexCandidate{ID: "cand-0001", Title: "c1", Status: model.ReflexCandidatePending})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/candidates/cand-0001/test-run":
			_ = json.NewEncoder(w).Encode(model.ReflexTrialReport{CandidateID: "cand-0001", DryRun: true, SideEffects: 0, ModelCalls: 0, Eligible: true})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/candidates/cand-0001/promote":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Name: "promoted", Status: model.ReflexRuleDraft, Version: 1})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Name: "daily-summary", Status: model.ReflexRuleDraft, Version: 1})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/test-run":
			_ = json.NewEncoder(w).Encode(model.ReflexTrialReport{RuleID: "rule-0001", DryRun: true, SideEffects: 0, ModelCalls: 0, Eligible: true, AuthOK: true})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/enable":
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Status: model.ReflexRuleEnabled, Version: 1, GrantID: "rgrant-0001"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/update":
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Status: model.ReflexRuleEnabled, Version: 2})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/pause":
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Status: model.ReflexRulePaused, Version: 2})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/rollback":
			var req model.ReflexRuleRollbackRequest
			if err := json.Unmarshal(rec.Body, &req); err != nil || req.TargetVersion != 1 {
				t.Fatalf("unexpected rollback body: %s", string(rec.Body))
			}
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Status: model.ReflexRulePaused, Version: 3})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/rules/rule-0001/revoke":
			_ = json.NewEncoder(w).Encode(model.ReflexRule{ID: "rule-0001", Status: model.ReflexRuleRevoked, Version: 3})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/reflex/rules":
			_ = json.NewEncoder(w).Encode([]model.ReflexRule{{ID: "rule-0001", Status: model.ReflexRuleRevoked}})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/reflex/runs":
			if r.URL.Query().Get("rule_id") != "rule-0001" {
				t.Fatalf("unexpected runs query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode([]model.ReflexRuleRun{{RunID: "rrun-0001", RuleID: "rule-0001", Status: model.ReflexRuleRunSucceeded}})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/events":
			_ = json.NewEncoder(w).Encode(model.ReflexEventDispatchResult{EventID: "ev-1", EventKind: "task.failed", ModelCalls: 0})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/judgments/rjudg-0001/resolve":
			var req map[string]string
			if err := json.Unmarshal(rec.Body, &req); err != nil || req["answer"] != "核对过了" {
				t.Errorf("wrong judgment answer: %s", rec.Body)
			}
			_ = json.NewEncoder(w).Encode(model.ReflexPendingJudgment{ID: "rjudg-0001", Status: model.ReflexJudgmentResolved})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/reflex/judgments":
			_ = json.NewEncoder(w).Encode([]model.ReflexPendingJudgment{{ID: "rjudg-0001", RuleID: "rule-0001", Status: model.ReflexJudgmentPendingModel}})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/grants/rgrant-0001/revoke":
			_ = json.NewEncoder(w).Encode(model.ReflexAuthGrant{ID: "rgrant-0001", Status: model.ReflexGrantRevoked})

		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	steps := []struct {
		stdin string
		args  []string
		want  string
	}{
		{`{"basis":"owner grant","workspace":"proj-alpha","allow_notify":true}`, []string{"reflex", "grant", "add", "--json-stdin"}, `"rgrant-0001"`},
		{`{"title":"c1","proposed_trigger":{"kind":"event","event_type":"task.failed"},"notification":{"recipient":"master"}}`, []string{"reflex", "candidate", "add", "--json-stdin"}, `"cand-0001"`},
		{"", []string{"reflex", "candidate", "test-run", "--id", "cand-0001"}, `"dry_run": true`},
		{"", []string{"reflex", "candidate", "promote", "--id", "cand-0001", "--grant", "rgrant-0001", "--recipient", "master"}, `"rule-0001"`},
		{`{"name":"daily-summary","trigger":{"kind":"schedule","cron_expr":"daily 08:00"},"scope":{"workspace":"proj-alpha","recipient":"master"},"notification":{"recipient":"master"}}`, []string{"reflex", "save", "--json-stdin"}, `"rule-0001"`},
		{"", []string{"reflex", "test-run", "--id", "rule-0001", "--grant", "rgrant-0001"}, `"side_effects": 0`},
		{"", []string{"reflex", "enable", "--id", "rule-0001", "--grant", "rgrant-0001"}, `"enabled"`},
		{`{"change_reason":"switch trigger"}`, []string{"reflex", "update", "--id", "rule-0001", "--json-stdin"}, `"version": 2`},
		{"", []string{"reflex", "pause", "--id", "rule-0001", "--reason", "hold"}, `"paused"`},
		{"", []string{"reflex", "rollback", "--id", "rule-0001", "--version", "1"}, `"version": 3`},
		{"", []string{"reflex", "revoke", "--id", "rule-0001", "--reason", "done"}, `"revoked"`},
		{"", []string{"reflex", "list", "--all"}, `"rule-0001"`},
		{"", []string{"reflex", "runs", "--rule", "rule-0001"}, `"rrun-0001"`},
		{`{"kind":"task.failed","workspace":"proj-alpha"}`, []string{"reflex", "emit", "--json-stdin"}, `"model_calls": 0`},
		{"", []string{"reflex", "resolve", "--id", "rjudg-0001", "--answer", "核对过了"}, `"resolved"`},
		{"", []string{"reflex", "judgments", "--rule", "rule-0001"}, `"rjudg-0001"`},
		{"", []string{"reflex", "grant", "revoke", "--id", "rgrant-0001", "--reason", "done"}, `"revoked"`},
	}

	for _, st := range steps {
		code, out, errOut := runCLI(t, st.stdin, st.args...)
		if code != 0 {
			t.Fatalf("dorothy %v failed: code=%d stderr=%s", st.args, code, errOut)
		}
		if !strings.Contains(out, st.want) {
			t.Fatalf("dorothy %v output missing %s: %s", st.args, st.want, out)
		}
	}
}
