package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxGV07ExplicitFilters = 4
	maxGV07TextRunes       = 256
	maxGV07WindowDays      = 365
)

// forbiddenViewReflexJSONKeys rejects raw request payloads that try to smuggle
// scripts, credentials, temporary view channels, UI selections, snapshot rows,
// or fork-local permissions into a persistent reflex candidate (GV-07 step 1, D171).
var forbiddenViewReflexJSONKeys = map[string]bool{
	"raw_script":        true,
	"script":            true,
	"code":              true,
	"shell":             true,
	"command_line":      true,
	"temp_ref":          true,
	"ephemeral_ref":     true,
	"selection":         true,
	"selection_ref":     true,
	"selected_rows":     true,
	"selected_row_refs": true,
	"snapshot_copy":     true,
	"snapshot_rows":     true,
	"projected_rows":    true,
	"fork_token":        true,
	"fork_grant":        true,
	"fork_permissions":  true,
	"channel_token":     true,
	"grant_token":       true,
	"session_token":     true,
	"attempt_token":     true,
	"bearer_token":      true,
	"credentials":       true,
	"credential":        true,
	"api_key":           true,
	"secret":            true,
	"secrets":           true,
	"password":          true,
	"raw_html":          true,
	"custom_html":       true,
	"model_context":     true,
	"unsent_draft":      true,
}

// ValidateViewReflexRawPayloadNoForbiddenKeys inspects raw JSON input for GV-07
// actions and fails closed when forbidden ephemeral/credential/script keys appear.
func ValidateViewReflexRawPayloadNoForbiddenKeys(raw json.RawMessage) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return walkForbiddenViewReflexJSON(generic, 0)
}

func walkForbiddenViewReflexJSON(v any, depth int) error {
	if depth > 12 {
		return errors.New("view reflex payload nesting depth exceeded")
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			lk := strings.ToLower(strings.TrimSpace(k))
			if forbiddenViewReflexJSONKeys[lk] {
				return fmt.Errorf("forbidden view reflex field %q cannot be persisted", k)
			}
			if err := walkForbiddenViewReflexJSON(child, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, el := range x {
			if err := walkForbiddenViewReflexJSON(el, depth+1); err != nil {
				return err
			}
		}
	case string:
		if containsForbiddenPinSecret(x) || containsExternalFenceMarker(x) {
			return errors.New("view reflex payload contains forbidden credential, token, fence, or html content")
		}
	}
	return nil
}

// GeneratedViewReflexFilter defines one explicitly opt-in, pure-data filter on
// an allowlisted managed task field (reflex.md §"从任务卡片提出长期行为").
// Local card filters are NOT copied into a rule unless explicitly opted in here.
type GeneratedViewReflexFilter struct {
	Field  string   `json:"field"`
	Op     string   `json:"op"`
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty"`
}

// Validate enforces the closed GV-06/GV-07 task field allowlist and pure-data ops.
func (f GeneratedViewReflexFilter) Validate() error {
	field := strings.TrimSpace(f.Field)
	if !IsAllowedTaskProjectionField(field) {
		return fmt.Errorf("filter field %q is not in allowed read-only task fields", f.Field)
	}
	op := strings.ToLower(strings.TrimSpace(f.Op))
	if !ValidReflexFilterOp(op) {
		return fmt.Errorf("unsupported filter op %q", f.Op)
	}
	if containsForbiddenPinSecret(f.Value) || containsExternalFenceMarker(f.Value) {
		return errors.New("filter value contains forbidden content")
	}
	for _, val := range f.Values {
		if containsForbiddenPinSecret(val) || containsExternalFenceMarker(val) {
			return errors.New("filter values contain forbidden content")
		}
	}
	if op == "in" && len(f.Values) == 0 {
		return fmt.Errorf("filter %q with op 'in' requires non-empty values", field)
	}
	return nil
}

// ToReflexFilter converts a validated GV-07 filter into P2-11/P2-12 ReflexFilter.
func (f GeneratedViewReflexFilter) ToReflexFilter() ReflexFilter {
	return ReflexFilter{
		Field:  strings.TrimSpace(f.Field),
		Op:     strings.ToLower(strings.TrimSpace(f.Op)),
		Value:  strings.TrimSpace(f.Value),
		Values: slices.Clone(f.Values),
	}
}

// Label renders a concise human-readable filter description for the review diff.
func (f GeneratedViewReflexFilter) Label() string {
	op := strings.ToLower(strings.TrimSpace(f.Op))
	switch op {
	case "in":
		return fmt.Sprintf("%s in [%s]", strings.TrimSpace(f.Field), strings.Join(f.Values, ", "))
	case "exists", "missing":
		return fmt.Sprintf("%s %s", strings.TrimSpace(f.Field), op)
	default:
		return fmt.Sprintf("%s %s %q", strings.TrimSpace(f.Field), op, strings.TrimSpace(f.Value))
	}
}

// GeneratedViewReflexProposeRequest extracts replayable read-only task query
// steps from either a verified GeneratedView (pinned OR unpinned!) or a verified
// GV-06 read-only task execution into an isolated P2-12 ReflexCandidate (GV-07).
type GeneratedViewReflexProposeRequest struct {
	DefinitionID         string                      `json:"definition_id,omitempty"`
	SourceExecutionID    string                      `json:"source_execution_id,omitempty"`
	ResultStepID         string                      `json:"result_step_id,omitempty"`
	ViewerSegmentID      string                      `json:"viewer_segment_id,omitempty"`
	WorkspaceID          string                      `json:"workspace_id,omitempty"`
	Name                 string                      `json:"name"`
	Description          string                      `json:"description,omitempty"`
	Trigger              ReflexTriggerSpec           `json:"trigger"`
	RelativeWindow       string                      `json:"relative_window,omitempty"`
	Recipient            string                      `json:"recipient"`
	ExplicitFilters      []GeneratedViewReflexFilter `json:"explicit_filters,omitempty"`
	LocalDisplayFilters  []GeneratedViewReflexFilter `json:"local_display_filters,omitempty"`
	GroupBy              string                      `json:"group_by,omitempty"`
	UnknownLabel         string                      `json:"unknown_label,omitempty"`
	ExitCondition        ReflexExitCondition         `json:"exit_condition,omitempty"`
	GrantExpiresAt       *time.Time                  `json:"grant_expires_at,omitempty"`
	NotificationTitle    string                      `json:"notification_title,omitempty"`
	NotificationTemplate string                      `json:"notification_template,omitempty"`
	Samples              []ReflexTrialSample         `json:"samples,omitempty"`
}

// Validate checks structural invariants fail-closed before Core loads sources.
func (r GeneratedViewReflexProposeRequest) Validate() error {
	if strings.TrimSpace(r.DefinitionID) == "" && strings.TrimSpace(r.SourceExecutionID) == "" {
		return errors.New("definition_id or source_execution_id is required")
	}
	if strings.TrimSpace(r.DefinitionID) != "" {
		if err := validateKeyComponent("definition_id", r.DefinitionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.SourceExecutionID) != "" {
		if err := validateKeyComponent("source_execution_id", r.SourceExecutionID); err != nil {
			return err
		}
		if strings.TrimSpace(r.ResultStepID) == "" {
			return errors.New("result_step_id is required when proposing from source_execution_id")
		}
		if err := validateKeyComponent("result_step_id", r.ResultStepID); err != nil {
			return err
		}
	}
	if err := validateSafeGV07Text("name", r.Name, maxGV07TextRunes, true); err != nil {
		return err
	}
	if err := validateSafeGV07Text("description", r.Description, maxGV07TextRunes*2, false); err != nil {
		return err
	}
	if err := validateSafeGV07Text("recipient", r.Recipient, 64, true); err != nil {
		return err
	}
	if isUnresolvedRelativeRef(r.Recipient) {
		return fmt.Errorf("recipient %q must be resolved explicitly (e.g. master)", r.Recipient)
	}
	if err := validateSafeGV07Text("notification_title", r.NotificationTitle, maxGV07TextRunes, false); err != nil {
		return err
	}
	if err := validateSafeGV07Text("notification_template", r.NotificationTemplate, maxGV07TextRunes*2, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.GroupBy) != "" && !IsAllowedTaskProjectionField(r.GroupBy) {
		return fmt.Errorf("group_by field %q is not in allowed read-only task fields", r.GroupBy)
	}
	if err := validateSafeGV07Text("unknown_label", r.UnknownLabel, 64, false); err != nil {
		return err
	}
	if len(r.ExplicitFilters) > maxGV07ExplicitFilters {
		return fmt.Errorf("explicit_filters exceeds limit of %d", maxGV07ExplicitFilters)
	}
	for i, f := range r.ExplicitFilters {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("explicit_filters[%d]: %w", i, err)
		}
	}
	for i, f := range r.LocalDisplayFilters {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("local_display_filters[%d]: %w", i, err)
		}
	}
	if r.ExitCondition.MaxFires < 0 {
		return fmt.Errorf("exit_condition.max_fires must be >= 0, got %d", r.ExitCondition.MaxFires)
	}
	// GV-07 v1 supports schedule triggers and read-only task.* event triggers only.
	kind := ReflexTriggerKind(strings.ToLower(strings.TrimSpace(string(r.Trigger.Kind))))
	switch kind {
	case ReflexTriggerSchedule:
		if strings.TrimSpace(r.Trigger.Timezone) == "" {
			return errors.New("schedule trigger requires an explicit IANA timezone (e.g. Asia/Shanghai)")
		}
		if r.Trigger.EffectiveCronExpr() == "" && strings.TrimSpace(r.Trigger.When) == "" && (r.Trigger.FireAt == nil || r.Trigger.FireAt.IsZero()) {
			return errors.New("schedule trigger requires cron_expr, interval, when, or fire_at")
		}
	case ReflexTriggerEvent:
		evType := strings.TrimSpace(r.Trigger.EventType)
		if evType != "task.failed" && evType != "task.completed" && evType != "task.updated" {
			return fmt.Errorf("unsupported event_type %q for GV-07 read-only task reflex (allowed: task.failed, task.completed, task.updated)", evType)
		}
		for i, f := range r.Trigger.Filters {
			if strings.TrimSpace(f.Field) == "" || !ValidReflexFilterOp(f.Op) {
				return fmt.Errorf("trigger.filters[%d] has invalid field or op %q", i, f.Op)
			}
		}
	default:
		return fmt.Errorf("unsupported trigger kind %q for GV-07 (allowed: schedule, event)", r.Trigger.Kind)
	}
	if rw := strings.TrimSpace(r.RelativeWindow); rw != "" {
		if _, err := ParseGV07RelativeWindowDays(rw); err != nil {
			return err
		}
	}
	return nil
}

// ParseGV07RelativeWindowDays validates bounded relative window strings such as
// "7d", "24h", or "14d" and returns the duration. Rejects negative, zero, or >365d.
func ParseGV07RelativeWindowDays(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	lower := strings.ToLower(s)
	if strings.HasSuffix(lower, "d") {
		numStr := strings.TrimSpace(lower[:len(lower)-1])
		days, err := strconv.Atoi(numStr)
		if err != nil || days <= 0 || days > maxGV07WindowDays {
			return 0, fmt.Errorf("invalid relative_window %q (must be 1d..%dd or positive duration)", raw, maxGV07WindowDays)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(lower)
	if err != nil || d <= 0 || d > time.Duration(maxGV07WindowDays)*24*time.Hour {
		return 0, fmt.Errorf("invalid relative_window %q (must be >0 and <= %dd)", raw, maxGV07WindowDays)
	}
	return d, nil
}

// GeneratedViewReflexReviewDiff presents the transparent confirmation review in
// trusted host UI before owner authorization (GV-07 step 2, generated-views.md §6).
type GeneratedViewReflexReviewDiff struct {
	CandidateID            string                      `json:"candidate_id"`
	CandidateDigest        string                      `json:"candidate_digest"`
	SourceDefinitionID     string                      `json:"source_definition_id,omitempty"`
	SourceExecutionID      string                      `json:"source_execution_id,omitempty"`
	SourcePinned           bool                        `json:"source_pinned"`
	TargetWorkspace        string                      `json:"target_workspace"`
	TargetAction           ActionName                  `json:"target_action"`
	AllowedActions         []ActionName                `json:"allowed_actions"`
	AllowWrite             bool                        `json:"allow_write"`
	AllowNotify            bool                        `json:"allow_notify"`
	Recipient              string                      `json:"recipient"`
	RelativeWindow         string                      `json:"relative_window,omitempty"`
	WindowLabel            string                      `json:"window_label,omitempty"`
	Timezone               string                      `json:"timezone,omitempty"`
	TriggerKind            ReflexTriggerKind           `json:"trigger_kind"`
	TriggerSummary         string                      `json:"trigger_summary"`
	GrantExpiresAt         *time.Time                  `json:"grant_expires_at,omitempty"`
	ExitCondition          ReflexExitCondition         `json:"exit_condition,omitempty"`
	ExitSummary            string                      `json:"exit_summary"`
	IncludedFilters        []GeneratedViewReflexFilter `json:"included_filters,omitempty"`
	ExcludedLocalFilters   []GeneratedViewReflexFilter `json:"excluded_local_filters,omitempty"`
	ExcludedEphemeralItems []string                    `json:"excluded_ephemeral_items"`
	ChangesFromOneOffQuery []string                    `json:"changes_from_one_off_query"`
}

// GeneratedViewReflexProposeResponse is returned by view.reflex.propose.
// Proposing a candidate NEVER creates an active rule, NEVER sends notifications,
// and NEVER consumes formal dedup records (GV-07-1).
type GeneratedViewReflexProposeResponse struct {
	Candidate          ReflexCandidate               `json:"candidate"`
	CandidateDigest    string                        `json:"candidate_digest"`
	Review             GeneratedViewReflexReviewDiff `json:"review"`
	SideEffects        int                           `json:"side_effects"`
	NotificationsSent  int                           `json:"notifications_sent"`
	DedupConsumed      int                           `json:"dedup_consumed"`
	ActiveRulesCreated int                           `json:"active_rules_created"`
}

// GeneratedViewReflexGrantSpec lets the owner mint an independent, read-only +
// notify-only durable ReflexAuthGrant scoped strictly to the candidate workspace
// during the trusted confirmation step (GV-07 step 1 & 2).
type GeneratedViewReflexGrantSpec struct {
	Basis       string     `json:"basis"`
	SourceMsgID string     `json:"source_msg_id,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// GeneratedViewReflexEnableRequest promotes and enables a reviewed candidate
// ONLY when ExpectedCandidateDigest matches the live candidate AND an active
// independent owner grant covers the rule (GV-07 step 2, GV-07-2).
type GeneratedViewReflexEnableRequest struct {
	CandidateID             string                        `json:"candidate_id"`
	ExpectedCandidateDigest string                        `json:"expected_candidate_digest"`
	GrantID                 string                        `json:"grant_id,omitempty"`
	CreateGrant             *GeneratedViewReflexGrantSpec `json:"create_grant,omitempty"`
	Name                    string                        `json:"name,omitempty"`
	Description             string                        `json:"description,omitempty"`
	Reason                  string                        `json:"reason,omitempty"`
}

// Validate enforces required candidate digest and explicit authorization source.
func (r GeneratedViewReflexEnableRequest) Validate() error {
	if err := validateKeyComponent("candidate_id", r.CandidateID); err != nil {
		return err
	}
	if strings.TrimSpace(r.ExpectedCandidateDigest) == "" {
		return errors.New("expected_candidate_digest is required to verify candidate version before enabling")
	}
	hasGrantID := strings.TrimSpace(r.GrantID) != ""
	hasCreate := r.CreateGrant != nil
	if !hasGrantID && !hasCreate {
		return errors.New("an independent long-term owner authorization (grant_id or create_grant) is required")
	}
	if hasGrantID && hasCreate {
		return errors.New("specify either grant_id or create_grant, not both")
	}
	if hasCreate {
		if err := validateSafeGV07Text("create_grant.basis", r.CreateGrant.Basis, maxGV07TextRunes, true); err != nil {
			return err
		}
	}
	if err := validateSafeGV07Text("name", r.Name, maxGV07TextRunes, false); err != nil {
		return err
	}
	if err := validateSafeGV07Text("description", r.Description, maxGV07TextRunes*2, false); err != nil {
		return err
	}
	if err := validateSafeGV07Text("reason", r.Reason, maxGV07TextRunes, false); err != nil {
		return err
	}
	return nil
}

// GeneratedViewReflexEnableResponse returns the newly enabled persistent rule,
// its independent durable grant, and proof of decoupling from pin state.
type GeneratedViewReflexEnableResponse struct {
	Rule               ReflexRule                    `json:"rule"`
	Grant              ReflexAuthGrant               `json:"grant"`
	CandidateID        string                        `json:"candidate_id"`
	CandidateDigest    string                        `json:"candidate_digest"`
	Review             GeneratedViewReflexReviewDiff `json:"review"`
	SourcePinned       bool                          `json:"source_pinned"`
	IndependentFromPin bool                          `json:"independent_from_pin"`
	ModelCalls         int                           `json:"model_calls"`
}

// GeneratedViewReflexRejectRequest declines a proposed candidate with zero side effects.
type GeneratedViewReflexRejectRequest struct {
	CandidateID string `json:"candidate_id"`
	Reason      string `json:"reason,omitempty"`
}

// GeneratedViewReflexRejectResponse proves zero notifications, zero writes, and
// zero dedup consumption when declining a candidate (GV-07-1).
type GeneratedViewReflexRejectResponse struct {
	Candidate         ReflexCandidate `json:"candidate"`
	Rejected          bool            `json:"rejected"`
	NotificationsSent int             `json:"notifications_sent"`
	BusinessWrites    int             `json:"business_writes"`
	DedupConsumed     int             `json:"dedup_consumed"`
	RulesCreated      int             `json:"rules_created"`
}

// GeneratedViewReflexDiscoverRequest queries persistent reflex rules (including
// unpinned / orphan-entry rules) for Schedule management & host navigation.
type GeneratedViewReflexDiscoverRequest struct {
	WorkspaceID  string `json:"workspace_id,omitempty"`
	DefinitionID string `json:"definition_id,omitempty"`
	IncludeAll   bool   `json:"include_all,omitempty"`
}

// GeneratedViewReflexDiscoveryItem represents one independently managed
// persistent reflex rule alongside its non-granting pin navigation links and
// read-only latest confirmed run summary (GV-07 step 3).
type GeneratedViewReflexDiscoveryItem struct {
	Rule                    ReflexRule          `json:"rule"`
	GrantStatus             ReflexGrantStatus   `json:"grant_status,omitempty"`
	GrantExpiresAt          *time.Time          `json:"grant_expires_at,omitempty"`
	SourceDefinitionID      string              `json:"source_definition_id,omitempty"`
	LinkedPinIDs            []string            `json:"linked_pin_ids,omitempty"`
	HasPinnedEntry          bool                `json:"has_pinned_entry"`
	OrphanFromPins          bool                `json:"orphan_from_pins"`
	LatestConfirmedRun      *ReflexRuleRun      `json:"latest_confirmed_run,omitempty"`
	LatestAttemptStatus     ReflexRuleRunStatus `json:"latest_attempt_status,omitempty"`
	LatestAttemptReason     string              `json:"latest_attempt_reason,omitempty"`
	ManageableInScheduleApp bool                `json:"manageable_in_schedule_app"`
	ReadOnlyResultView      bool                `json:"read_only_result_view"`
}

// GeneratedViewReflexDiscoveryResponse is returned by view.reflex.discover.
type GeneratedViewReflexDiscoveryResponse struct {
	WorkspaceID      string                             `json:"workspace_id,omitempty"`
	Items            []GeneratedViewReflexDiscoveryItem `json:"items"`
	TotalRules       int                                `json:"total_rules"`
	OrphanEntryCount int                                `json:"orphan_entry_count"`
}

// ComputeReflexCandidateDigest returns a deterministic SHA-256 hex digest over
// the candidate's replayable execution contract so any post-review modification
// invalidates confirmation and blocks enabling fail-closed (GV-07 step 2, GV-07-2).
func ComputeReflexCandidateDigest(c ReflexCandidate) string {
	type canonicalPayload struct {
		ID              string                  `json:"id"`
		Title           string                  `json:"title"`
		Summary         string                  `json:"summary"`
		Origin          ReflexCandidateOrigin   `json:"origin"`
		ProposedTrigger ReflexTriggerSpec       `json:"proposed_trigger"`
		Scope           ReflexScopeSpec         `json:"scope"`
		Plan            TemporaryReflexRequest  `json:"plan"`
		Condition       *ReflexConditionSpec    `json:"condition,omitempty"`
		Notification    *ReflexNotificationSpec `json:"notification,omitempty"`
		ExitCondition   ReflexExitCondition     `json:"exit_condition"`
	}
	raw, _ := json.Marshal(canonicalPayload{
		ID:              strings.TrimSpace(c.ID),
		Title:           strings.TrimSpace(c.Title),
		Summary:         strings.TrimSpace(c.Summary),
		Origin:          c.Origin,
		ProposedTrigger: c.ProposedTrigger,
		Scope:           c.Scope,
		Plan:            c.Plan,
		Condition:       c.Condition,
		Notification:    c.Notification,
		ExitCondition:   c.ExitCondition,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func validateSafeGV07Text(field, val string, maxRunes int, required bool) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	if len([]rune(trimmed)) > maxRunes {
		return fmt.Errorf("%s exceeds %d runes", field, maxRunes)
	}
	for _, r := range trimmed {
		if r == 0 || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return fmt.Errorf("%s contains invalid control character", field)
		}
	}
	if containsForbiddenPinSecret(trimmed) || containsExternalFenceMarker(trimmed) {
		return fmt.Errorf("%s contains forbidden credential, token, fence, or html content", field)
	}
	return nil
}
