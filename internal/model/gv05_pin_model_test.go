package model

import (
	"encoding/json"
	"testing"
	"time"
)

func TestGV05_ModelPinEntryValidationAndNonGrantingInvariants(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	src := GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-main",
		MessageID:   "seg-main#001",
		BlockID:     "dv-0",
	}
	entry := PinnedGeneratedViewEntry{
		PinID:           "gvpin-1",
		WorkspaceID:     "ws-alpha",
		DefinitionID:    "gvdef-1",
		PresentationRev: 1,
		SnapshotID:      "gvsnap-1",
		SourceKey:       src,
		Label:           "最近七天失败任务",
		Order:           0,
		Version:         1,
		TrustLevel:      ViewTrustHostVerified,
		Capability:      PinnedViewRefreshable,
		ObservedAt:      now,
		QueryRef: &PinnedViewQueryRef{
			ActionName:        ActionTaskList,
			SourceExecutionID: "run-1",
			ResultStepID:      "step-1",
			AllowedFields:     []string{"id", "reason"},
			Refreshable:       true,
			GrantsAuthority:   false,
		},
		RuleRefs: []PinnedViewRuleNavRef{
			{RuleID: "rule-1", RuleName: "每日提醒", GrantsAuthority: false},
		},
		Preferences: PinnedViewPreferences{
			SortColumn:   "id",
			SortAsc:      true,
			FilterColumn: "reason",
			FilterValue:  "test_failure",
		},
		Dormant:   true,
		PinnedAt:  now,
		UpdatedAt: now,
	}
	if err := entry.Validate(); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	if badge := entry.StatusBadge(); badge != "已固定 · 休眠 · 可刷新" {
		t.Fatalf("unexpected StatusBadge: %q", badge)
	}

	// Non-dormant entry must fail closed.
	nonDormant := entry.Clone()
	nonDormant.Dormant = false
	if err := nonDormant.Validate(); err == nil {
		t.Fatalf("expected non-dormant pin entry to fail validation")
	}

	// QueryRef with GrantsAuthority=true or mutating action must fail closed.
	badQueryAuth := entry.Clone()
	badQueryAuth.QueryRef.GrantsAuthority = true
	if err := badQueryAuth.Validate(); err == nil {
		t.Fatalf("expected granting QueryRef to fail validation")
	}
	badQueryMut := entry.Clone()
	badQueryMut.QueryRef.ActionName = ActionTaskComplete
	if err := badQueryMut.Validate(); err == nil {
		t.Fatalf("expected mutating action in QueryRef to fail validation")
	}

	// RuleRef with GrantsAuthority=true must fail closed.
	badRule := entry.Clone()
	badRule.RuleRefs[0].GrantsAuthority = true
	if err := badRule.Validate(); err == nil {
		t.Fatalf("expected granting RuleRef to fail validation")
	}

	// Workspace mismatch between WorkspaceID and SourceKey.WorkspaceID must fail closed.
	badWS := entry.Clone()
	badWS.WorkspaceID = "ws-beta"
	if err := badWS.Validate(); err == nil {
		t.Fatalf("expected workspace mismatch to fail validation")
	}
}

func TestGV05_ModelPinForbiddenPayloadAndPreferencesSanitizer(t *testing.T) {
	forbidden := []string{
		`{"workspace_id":"ws-a","channel_token":"secret"}`,
		`{"workspace_id":"ws-a","nested":{"raw_html":"<html></html>"}}`,
		`{"workspace_id":"ws-a","unsent_draft":"my draft"}`,
		`{"workspace_id":"ws-a","credentials":"abc"}`,
		`{"workspace_id":"ws-a","sensitive_inputs":{"k":"v"}}`,
		`{"workspace_id":"ws-a","label":"Bearer eyJhbGciOiJIUzI1NiJ9"}`,
		`{"workspace_id":"ws-a","label":"sk-1234567890abcdef"}`,
	}
	for _, raw := range forbidden {
		if err := ValidatePinRawPayloadNoForbiddenKeys(json.RawMessage(raw)); err == nil {
			t.Fatalf("expected forbidden payload %s to be rejected", raw)
		}
	}

	if _, err := SanitizePinnedViewPreferences(PinnedViewPreferences{
		FilterColumn: "reason",
		FilterValue:  "DOROTHY_OWNER_TOKEN=secret123",
	}); err == nil {
		t.Fatalf("expected secret token in FilterValue to be rejected")
	}

	clean, err := SanitizePinnedViewPreferences(PinnedViewPreferences{
		SortColumn:        "last_failed_at",
		SortAsc:           false,
		FilterColumn:      "failure_reason",
		FilterValue:       "test_failure",
		ActiveTab:         1,
		CollapsedSections: []string{"sec_a", "sec_a", "sec_b"},
		CompactMode:       true,
	})
	if err != nil {
		t.Fatalf("SanitizePinnedViewPreferences valid input failed: %v", err)
	}
	if len(clean.CollapsedSections) != 2 {
		t.Fatalf("expected deduplicated CollapsedSections, got %+v", clean.CollapsedSections)
	}
}
