package model

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type stubViewBindingVerifier struct {
	ev  *VerifiedExecutionEvidence
	err error
}

func (s stubViewBindingVerifier) VerifyExecutionBinding(ViewBindingRequest) (*VerifiedExecutionEvidence, error) {
	return s.ev, s.err
}

func TestGV01_SourceKeyValidationAndCollisionResistance(t *testing.T) {
	k1 := GeneratedViewSourceKey{
		WorkspaceID: "ws:a",
		SegmentID:   "seg",
		MessageID:   "msg-1",
		BlockID:     "dv-0",
	}
	k2 := GeneratedViewSourceKey{
		WorkspaceID: "ws",
		SegmentID:   "a:seg",
		MessageID:   "msg-1",
		BlockID:     "dv-0",
	}
	if err := k1.Validate(); err != nil {
		t.Fatalf("k1.Validate: %v", err)
	}
	if err := k2.Validate(); err != nil {
		t.Fatalf("k2.Validate: %v", err)
	}
	if k1.CanonicalKey() == k2.CanonicalKey() {
		t.Fatalf("expected distinct canonical keys, both produced %q", k1.CanonicalKey())
	}

	invalidKeys := []GeneratedViewSourceKey{
		{WorkspaceID: "", SegmentID: "s", MessageID: "m", BlockID: "b"},
		{WorkspaceID: " ws ", SegmentID: "s", MessageID: "m", BlockID: "b"},
		{WorkspaceID: "ws", SegmentID: "s\x00", MessageID: "m", BlockID: "b"},
		{WorkspaceID: "ws", SegmentID: "s", MessageID: "m\n", BlockID: "b"},
		{WorkspaceID: "ws", SegmentID: "s", MessageID: "m", BlockID: strings.Repeat("x", 129)},
	}
	for i, bad := range invalidKeys {
		if err := bad.Validate(); err == nil {
			t.Errorf("case %d (%+v): expected validation error", i, bad)
		}
	}

	sk := GeneratedViewStreamKey{WorkspaceID: "ws-1", SegmentID: "seg-1", TurnID: "turn-1", BlockIndex: 0}
	if err := sk.Validate(); err != nil {
		t.Fatalf("valid stream key rejected: %v", err)
	}
	badStream := GeneratedViewStreamKey{WorkspaceID: "ws-1", SegmentID: "seg-1", TurnID: "turn-1", BlockIndex: -1}
	if err := badStream.Validate(); err == nil {
		t.Fatal("negative block_index must be rejected")
	}
}

func TestGV01_ProvenanceSanitizationBlocksModelSelfAssignment(t *testing.T) {
	hostSrc := GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-1",
		MessageID:   "msg-1",
		BlockID:     "dv-0",
	}
	spoofed := GeneratedViewProvenance{
		SourceKey: GeneratedViewSourceKey{
			WorkspaceID: "ws-other",
			SegmentID:   "seg-other",
			MessageID:   "msg-other",
			BlockID:     "dv-9",
		},
		TrustLevel: ViewTrustHostVerified,
		CallerKind: CallerSegmentAttempt,
		CallerID:   "dot-1",
	}
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	sanitized := SanitizeUntrustedProvenance(hostSrc, spoofed, now)
	if !sanitized.SourceKey.Equal(hostSrc) {
		t.Fatalf("host source_key overwritten: got %+v", sanitized.SourceKey)
	}
	if sanitized.TrustLevel != ViewTrustModelStatic {
		t.Fatalf("untrusted provenance kept trust_level %q, want %q", sanitized.TrustLevel, ViewTrustModelStatic)
	}

	// Snapshot validation must reject host_verified without matching read-only binding.
	badSnaps := []struct {
		name string
		snap GeneratedViewResultSnapshot
	}{
		{
			name: "verified without execution id",
			snap: GeneratedViewResultSnapshot{
				SnapshotID: "gvsnap-1", DefinitionID: "gvdef-1", CompatiblePresentationRev: 1,
				SourceKey: hostSrc, TrustLevel: ViewTrustHostVerified, Status: SnapshotStatusVerified,
			},
		},
		{
			name: "verified with mutating action",
			snap: GeneratedViewResultSnapshot{
				SnapshotID: "gvsnap-1", DefinitionID: "gvdef-1", CompatiblePresentationRev: 1,
				SourceKey: hostSrc, TrustLevel: ViewTrustHostVerified, Status: SnapshotStatusVerified,
				SourceExecutionID: "run-1",
				Binding:           &SnapshotBindingSpec{ActionName: ActionTaskUpdate, SourceExecutionID: "run-1", ResultStepID: "s1", Refreshable: true},
			},
		},
		{
			name: "static marked refreshable",
			snap: GeneratedViewResultSnapshot{
				SnapshotID: "gvsnap-1", DefinitionID: "gvdef-1", CompatiblePresentationRev: 1,
				SourceKey: hostSrc, TrustLevel: ViewTrustModelStatic, Status: SnapshotStatusStatic,
				Binding: &SnapshotBindingSpec{ActionName: ActionTaskList, SourceExecutionID: "run-1", ResultStepID: "s1", Refreshable: true},
			},
		},
		{
			name: "static marked verified status",
			snap: GeneratedViewResultSnapshot{
				SnapshotID: "gvsnap-1", DefinitionID: "gvdef-1", CompatiblePresentationRev: 1,
				SourceKey: hostSrc, TrustLevel: ViewTrustModelStatic, Status: SnapshotStatusVerified,
			},
		},
	}
	for _, tc := range badSnaps {
		if err := tc.snap.Validate(); err == nil {
			t.Errorf("%s: expected validation failure", tc.name)
		}
	}
}

func TestGV01_ControlDescriptorCompatibilityAndValueValidation(t *testing.T) {
	minV, maxV := 1.0, 10.0
	base := ControlDescriptor{
		ControlID:    "workers",
		Stable:       true,
		NodeType:     ProjectedNodeSlider,
		ValueKind:    ControlValueNumber,
		DefaultValue: ProjectedNumber(2, "2"),
		Constraint:   ControlConstraint{Min: &minV, Max: &maxV, SemanticKey: "concurrency"},
	}
	same := base
	if ok, reason := base.CompatibleWith(same); !ok {
		t.Fatalf("identical stable control should be compatible, got %q", reason)
	}

	anon := base
	anon.Stable = false
	anon.ControlID = ""
	anon.EphemeralID = "anon/n0.0"
	if ok, reason := anon.CompatibleWith(base); ok || reason != "anonymous_control_not_portable" {
		t.Fatalf("anonymous control should not be portable: ok=%v reason=%q", ok, reason)
	}

	diffType := base
	diffType.NodeType = ProjectedNodeNumber
	if ok, reason := base.CompatibleWith(diffType); ok || reason != "node_type_changed" {
		t.Fatalf("changed node type must fail compatibility: ok=%v reason=%q", ok, reason)
	}

	diffSem := base
	diffSem.Constraint.SemanticKey = "timeout_sec"
	if ok, reason := base.CompatibleWith(diffSem); ok || reason != "semantic_key_changed" {
		t.Fatalf("changed semantic key must fail compatibility: ok=%v reason=%q", ok, reason)
	}

	if err := base.ValidateValue(ProjectedNumber(4, "4")); err != nil {
		t.Fatalf("valid in-range value rejected: %v", err)
	}
	if err := base.ValidateValue(ProjectedNumber(11, "11")); err == nil {
		t.Fatal("out-of-range value must be rejected")
	}
	if err := base.ValidateValue(ProjectedString("4")); err == nil {
		t.Fatal("wrong type value must be rejected")
	}

	choice := ControlDescriptor{
		ControlID:  "reason",
		Stable:     true,
		NodeType:   ProjectedNodeChoice,
		ValueKind:  ControlValueString,
		Constraint: ControlConstraint{AllowedValues: []string{"all", "test_failure"}},
	}
	if err := choice.ValidateValue(ProjectedString("test_failure")); err != nil {
		t.Fatalf("allowed option rejected: %v", err)
	}
	if err := choice.ValidateValue(ProjectedString("injected")); err == nil {
		t.Fatal("disallowed option must be rejected")
	}
}

func TestGV01_BindingVerificationFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	req := ViewBindingRequest{
		SourceExecutionID: "run-42",
		ResultStepID:      "step-1",
		AllowedFields:     []string{"id", "reason"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         "seg-1",
		TurnID:            "turn-1",
		BlockID:           "dv-0",
		CallerKind:        CallerSegmentAttempt,
		CallerID:          "dot-main",
	}
	validEv := func() *VerifiedExecutionEvidence {
		return &VerifiedExecutionEvidence{
			ExecutionID:     "run-42",
			StepID:          "step-1",
			ActionName:      ActionTaskList,
			ReadOnly:        true,
			WorkspaceID:     "ws-alpha",
			SegmentID:       "seg-1",
			TurnID:          "turn-1",
			CallerKind:      CallerSegmentAttempt,
			CallerID:        "dot-main",
			ObservedAt:      now,
			ExpiresAt:       now.Add(10 * time.Minute),
			Coverage:        SnapshotCoverage{Status: CoverageComplete, WorkspaceID: "ws-alpha", ScannedRecords: 2, MatchedRecords: 2},
			AvailableFields: []string{"id", "reason", "secret_internal"},
			Rows: []map[string]ProjectedValue{
				{"id": ProjectedString("t1"), "reason": ProjectedString("test_failure"), "secret_internal": ProjectedString("hide-me")},
				{"id": ProjectedString("t2"), "secret_internal": ProjectedString("hide-me-2")},
			},
		}
	}

	// Valid verified binding projects only AllowedFields and keeps missing field null.
	okRes := EvaluateViewBinding(req, stubViewBindingVerifier{ev: validEv()}, now)
	if !okRes.Verified || okRes.TrustLevel != ViewTrustHostVerified || okRes.Status != SnapshotStatusVerified {
		t.Fatalf("expected verified binding, got %+v", okRes)
	}
	if len(okRes.ProjectedRows) != 2 {
		t.Fatalf("expected 2 projected rows, got %d", len(okRes.ProjectedRows))
	}
	if _, leaked := okRes.ProjectedRows[0]["secret_internal"]; leaked {
		t.Fatal("unrequested field leaked into projected row")
	}
	if okRes.ProjectedRows[1]["reason"].Kind != ProjectedValNull {
		t.Fatalf("missing field must stay null (not zero-filled), got %+v", okRes.ProjectedRows[1]["reason"])
	}

	// Fail-closed matrix: forged, nil verifier, expired, mutating, mismatched scope, unapproved field.
	failCases := []struct {
		name     string
		req      ViewBindingRequest
		verifier ViewBindingVerifier
		wantSub  string
	}{
		{"nil verifier", req, nil, "binding_verifier_unavailable"},
		{"forged exec id", req, stubViewBindingVerifier{err: errors.New("not found")}, "execution_not_verified"},
		{"exec id mismatch", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.ExecutionID = "run-other"; return e }()}, "execution_id_mismatch"},
		{"mutating flag", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.ReadOnly = false; return e }()}, "mutating_execution_forbidden"},
		{"mutating action", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.ActionName = ActionTaskUpdate; return e }()}, "action_not_allowed_readonly"},
		{"workspace mismatch", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.WorkspaceID = "ws-beta"; return e }()}, "workspace_mismatch"},
		{"segment mismatch", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.SegmentID = "seg-other"; return e }()}, "segment_mismatch"},
		{"turn mismatch", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.TurnID = "turn-old"; return e }()}, "turn_mismatch"},
		{"caller mismatch", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.CallerID = "other-agent"; return e }()}, "caller_mismatch"},
		{"expired", req, stubViewBindingVerifier{ev: func() *VerifiedExecutionEvidence { e := validEv(); e.ExpiresAt = now.Add(-time.Second); return e }()}, "binding_expired"},
		{"unapproved field", func() ViewBindingRequest { r := req; r.AllowedFields = []string{"id", "nonexistent"}; return r }(), stubViewBindingVerifier{ev: validEv()}, "field_not_approved"},
		{"wildcard field syntax", func() ViewBindingRequest { r := req; r.AllowedFields = []string{"*"}; return r }(), stubViewBindingVerifier{ev: validEv()}, "invalid_binding_request"},
	}
	for _, tc := range failCases {
		res := EvaluateViewBinding(tc.req, tc.verifier, now)
		if res.Verified || res.TrustLevel == ViewTrustHostVerified || res.Binding != nil {
			t.Errorf("%s: must never obtain host_verified, got %+v", tc.name, res)
		}
		if !strings.Contains(res.DegradeReason, tc.wantSub) {
			t.Errorf("%s: degrade reason %q does not contain %q", tc.name, res.DegradeReason, tc.wantSub)
		}
	}

	// ResolveBlockBindings: 0 -> static, >1 -> duplicate_block_binding fail-closed.
	staticRes := ResolveBlockBindings(nil, stubViewBindingVerifier{ev: validEv()}, now)
	if staticRes.Verified || staticRes.TrustLevel != ViewTrustModelStatic || staticRes.Status != SnapshotStatusStatic {
		t.Fatalf("0 bindings must resolve static, got %+v", staticRes)
	}
	dupRes := ResolveBlockBindings([]ViewBindingRequest{req, req}, stubViewBindingVerifier{ev: validEv()}, now)
	if dupRes.Verified || dupRes.TrustLevel == ViewTrustHostVerified || dupRes.DegradeReason != "duplicate_block_binding" {
		t.Fatalf("duplicate block bindings must fail closed, got %+v", dupRes)
	}
}

func TestGV01_CoverageFromReflex(t *testing.T) {
	partial := CoverageFromReflex(ReflexCoverage{
		ScannedRecords: 20,
		MatchedRecords: 5,
		TotalKnown:     30,
		Incomplete:     true,
		UnknownCount:   2,
		MissingPages:   []int{3},
		Gaps:           []string{"page_3_timeout"},
	}, "ws-alpha", "last_7_days")
	if partial.Status != CoveragePartial || partial.UnknownCount != 2 || len(partial.MissingPages) != 1 {
		t.Fatalf("unexpected partial coverage: %+v", partial)
	}
	empty := CoverageFromReflex(ReflexCoverage{Empty: true, Complete: true}, "ws-alpha", "last_7_days")
	if empty.Status != CoverageEmpty {
		t.Fatalf("expected empty coverage, got %+v", empty)
	}
}
