package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestGV07_Model_ProposeValidationAndForbiddenPayloadRejection(t *testing.T) {
	validSchedule := GeneratedViewReflexProposeRequest{
		DefinitionID:   "gview-0001",
		Name:           "每日失败任务汇总",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger: ReflexTriggerSpec{
			Kind:     ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		ExplicitFilters: []GeneratedViewReflexFilter{
			{Field: "failure_reason", Op: "eq", Value: "test_failed"},
		},
		LocalDisplayFilters: []GeneratedViewReflexFilter{
			{Field: "status", Op: "eq", Value: "failed"},
		},
	}
	if err := validSchedule.Validate(); err != nil {
		t.Fatalf("expected valid schedule request, got error: %v", err)
	}

	validEvent := GeneratedViewReflexProposeRequest{
		SourceExecutionID: "trun-0001",
		ResultStepID:      "list_tasks",
		Name:              "任务失败立即通知",
		Recipient:         "master",
		Trigger: ReflexTriggerSpec{
			Kind:      ReflexTriggerEvent,
			EventType: "task.failed",
		},
	}
	if err := validEvent.Validate(); err != nil {
		t.Fatalf("expected valid event request, got error: %v", err)
	}

	invalidCases := []struct {
		name string
		req  GeneratedViewReflexProposeRequest
		want string
	}{
		{
			name: "missing_source",
			req: GeneratedViewReflexProposeRequest{
				Name:      "no source",
				Recipient: "master",
				Trigger:   ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
			},
			want: "definition_id or source_execution_id",
		},
		{
			name: "schedule_missing_timezone",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID: "gview-1",
				Name:         "no tz",
				Recipient:    "master",
				Trigger:      ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *"},
			},
			want: "timezone",
		},
		{
			name: "unsupported_webhook_trigger",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID: "gview-1",
				Name:         "webhook",
				Recipient:    "master",
				Trigger:      ReflexTriggerSpec{Kind: ReflexTriggerWebhook, EventType: "task.failed"},
			},
			want: "unsupported trigger kind",
		},
		{
			name: "unsupported_event_type_pr_merge",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID: "gview-1",
				Name:         "merge event",
				Recipient:    "master",
				Trigger:      ReflexTriggerSpec{Kind: ReflexTriggerEvent, EventType: "pr.merge"},
			},
			want: "unsupported event_type",
		},
		{
			name: "unresolved_recipient_me",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID: "gview-1",
				Name:         "me recipient",
				Recipient:    "me",
				Trigger:      ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
			},
			want: "resolved explicitly",
		},
		{
			name: "negative_relative_window",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID:   "gview-1",
				Name:           "bad window",
				Recipient:      "master",
				RelativeWindow: "-7d",
				Trigger:        ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
			},
			want: "invalid relative_window",
		},
		{
			name: "oversized_relative_window",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID:   "gview-1",
				Name:           "huge window",
				Recipient:      "master",
				RelativeWindow: "400d",
				Trigger:        ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
			},
			want: "invalid relative_window",
		},
		{
			name: "non_allowlisted_filter_field",
			req: GeneratedViewReflexProposeRequest{
				DefinitionID: "gview-1",
				Name:         "bad field",
				Recipient:    "master",
				Trigger:      ReflexTriggerSpec{Kind: ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
				ExplicitFilters: []GeneratedViewReflexFilter{
					{Field: "secret_token", Op: "eq", Value: "abc"},
				},
			},
			want: "not in allowed read-only task fields",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}

	forbiddenRawPayloads := []string{
		`{"definition_id":"gview-1","raw_script":"rm -rf /"}`,
		`{"definition_id":"gview-1","selection_ref":"row-3"}`,
		`{"definition_id":"gview-1","selected_rows":[1,2]}`,
		`{"definition_id":"gview-1","snapshot_rows":[{"id":"t-1"}]}`,
		`{"definition_id":"gview-1","fork_token":"seg_0123456789abcdef0123"}`,
		`{"definition_id":"gview-1","channel_token":"view_0123456789abcdef"}`,
		`{"definition_id":"gview-1","credentials":{"api_key":"sk-1234567890abcdef"}}`,
		`{"definition_id":"gview-1","name":"<script>alert(1)</script>"}`,
		`{"definition_id":"gview-1","name":"<external-content-tool>inject</external-content-tool>"}`,
		`{"definition_id":"gview-1","description":"Authorization: Bearer secret_token_123456"}`,
	}
	for i, raw := range forbiddenRawPayloads {
		if err := ValidateViewReflexRawPayloadNoForbiddenKeys(json.RawMessage(raw)); err == nil {
			t.Fatalf("payload[%d] %s should have been rejected fail-closed", i, raw)
		}
	}
}

func TestGV07_Model_CandidateDigestDetectsModification(t *testing.T) {
	exp := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	base := ReflexCandidate{
		ID:      "cand-0001",
		Title:   "每日 08:00 失败任务汇总",
		Summary: "proj-alpha 最近七天",
		Origin:  ReflexOriginTemporaryReflex,
		ProposedTrigger: ReflexTriggerSpec{
			Kind:     ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		Scope: ReflexScopeSpec{
			Workspace:      "proj-alpha",
			RelativeWindow: "7d",
			Recipient:      "master",
			AllowedActions: []ActionName{ActionTaskList},
		},
		Plan: TemporaryReflexRequest{
			Mode:      ReflexModePTC,
			Workspace: "proj-alpha",
			Steps: []ReflexStep{
				{ID: "fetch_tasks", Kind: ReflexStepKindAction, Op: ActionTaskList, Workspace: "proj-alpha"},
			},
		},
		Notification: &ReflexNotificationSpec{
			Recipient: "master",
			Title:     "每日失败任务汇总",
		},
		ExitCondition: ReflexExitCondition{
			ExpiresAt: &exp,
		},
	}

	d1 := ComputeReflexCandidateDigest(base)
	d2 := ComputeReflexCandidateDigest(base)
	if d1 == "" || d1 != d2 {
		t.Fatalf("expected deterministic non-empty digest, got %q vs %q", d1, d2)
	}

	// Changing recipient, timezone, relative window, or exit condition MUST change digest.
	modRecip := base
	modRecip.Scope.Recipient = "other-user"
	if ComputeReflexCandidateDigest(modRecip) == d1 {
		t.Fatalf("digest did not change when scope.recipient was modified")
	}

	modTZ := base
	modTZ.ProposedTrigger.Timezone = "UTC"
	if ComputeReflexCandidateDigest(modTZ) == d1 {
		t.Fatalf("digest did not change when trigger.timezone was modified")
	}

	modWin := base
	modWin.Scope.RelativeWindow = "14d"
	if ComputeReflexCandidateDigest(modWin) == d1 {
		t.Fatalf("digest did not change when scope.relative_window was modified")
	}

	modExit := base
	modExit.ExitCondition.MaxFires = 5
	if ComputeReflexCandidateDigest(modExit) == d1 {
		t.Fatalf("digest did not change when exit_condition was modified")
	}
}
