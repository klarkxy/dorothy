package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// PinnedViewDormancyLabel is the canonical host-rendered read-only dormant
// status badge displayed for persisted pinned Generated Views (GV-05, D169).
const PinnedViewDormancyLabel = "已固定 · 休眠"

const (
	maxPinnedViewLabelRunes    = 128
	maxPinnedViewPrefStrRunes  = 128
	maxPinnedViewCollapsedSecs = 32
	maxPinnedViewRuleNavRefs   = 32
)

// PinnedViewAvailability reports the local startup/list visibility check result
// of a persisted pinned Generated View without executing any query or model turn.
type PinnedViewAvailability string

const (
	PinnedViewAvailable         PinnedViewAvailability = "available"
	PinnedViewMissingDefinition PinnedViewAvailability = "missing_definition"
	PinnedViewMissingSnapshot   PinnedViewAvailability = "missing_snapshot"
	PinnedViewMissingHistory    PinnedViewAvailability = "missing_history"
	PinnedViewCorrupted         PinnedViewAvailability = "corrupted"
	PinnedViewRevoked           PinnedViewAvailability = "revoked"
	PinnedViewOutOfScope        PinnedViewAvailability = "out_of_scope"
)

// PinnedViewRefreshCapability distinguishes static snapshot-only pinned entries
// from entries referencing a verified read-only query recipe (D169, D170).
type PinnedViewRefreshCapability string

const (
	PinnedViewSnapshotOnly PinnedViewRefreshCapability = "snapshot_only"
	PinnedViewRefreshable  PinnedViewRefreshCapability = "refreshable"
)

// CapabilityLabel returns the human-readable Chinese capability badge.
func (c PinnedViewRefreshCapability) CapabilityLabel() string {
	if c == PinnedViewRefreshable {
		return "可刷新"
	}
	return "仅快照"
}

// PinnedViewQueryRef stores a strictly NON-GRANTING reference to a verified
// read-only query recipe associated with a pinned view (D169, GV-05 step 1).
// GrantsAuthority MUST always remain false; pinning never grants execution
// authority or schedules background work.
type PinnedViewQueryRef struct {
	ActionName        ActionName `json:"action_name"`
	SourceExecutionID string     `json:"source_execution_id,omitempty"`
	ResultStepID      string     `json:"result_step_id,omitempty"`
	AllowedFields     []string   `json:"allowed_fields,omitempty"`
	Refreshable       bool       `json:"refreshable"`
	GrantsAuthority   bool       `json:"grants_authority"`
}

// Clone returns a deep copy with GrantsAuthority forced false.
func (q PinnedViewQueryRef) Clone() PinnedViewQueryRef {
	cp := q
	cp.AllowedFields = slices.Clone(q.AllowedFields)
	cp.GrantsAuthority = false
	return cp
}

// Validate checks that QueryRef carries no execution authority and references
// only a registered read-only action.
func (q PinnedViewQueryRef) Validate() error {
	if q.GrantsAuthority {
		return errors.New("query_ref cannot grant execution authority")
	}
	if q.ActionName != "" {
		spec, ok := LookupActionSpec(q.ActionName)
		if !ok || spec.Mutating {
			return fmt.Errorf("query_ref action %q must be a registered read-only action", q.ActionName)
		}
	}
	if len(q.AllowedFields) > maxBindingAllowedFields {
		return fmt.Errorf("query_ref allowed_fields exceeds %d", maxBindingAllowedFields)
	}
	for _, f := range q.AllowedFields {
		if !isSafeFieldName(f) {
			return fmt.Errorf("query_ref invalid field %q", f)
		}
	}
	return nil
}

// PinnedViewRuleNavRef stores a strictly NON-GRANTING navigation link from a
// pinned view to an independently managed persistent reflex rule (D169, D171).
// Pinning never creates/enables a rule; unpinning never deletes/stops a rule.
type PinnedViewRuleNavRef struct {
	RuleID          string `json:"rule_id"`
	RuleName        string `json:"rule_name,omitempty"`
	GrantsAuthority bool   `json:"grants_authority"`
}

// Validate verifies rule navigation metadata is safe and non-granting.
func (r PinnedViewRuleNavRef) Validate() error {
	if r.GrantsAuthority {
		return errors.New("rule_ref cannot grant execution authority")
	}
	if err := validateKeyComponent("rule_id", r.RuleID); err != nil {
		return err
	}
	if containsForbiddenPinSecret(r.RuleName) {
		return errors.New("rule_name contains forbidden credential pattern")
	}
	return nil
}

// PinnedViewPreferences is the closed allowlist of non-sensitive local UI
// preferences that may be saved alongside a pinned entry (GV-05 step 1–2).
// It intentionally excludes channel tokens, credentials, raw HTML, selections,
// sensitive inputs, unsent drafts, and model context.
type PinnedViewPreferences struct {
	SortColumn        string   `json:"sort_column,omitempty"`
	SortAsc           bool     `json:"sort_asc,omitempty"`
	FilterColumn      string   `json:"filter_column,omitempty"`
	FilterValue       string   `json:"filter_value,omitempty"`
	ActiveTab         int      `json:"active_tab,omitempty"`
	CollapsedSections []string `json:"collapsed_sections,omitempty"`
	CompactMode       bool     `json:"compact_mode,omitempty"`
}

// Clone returns a deep copy of PinnedViewPreferences.
func (p PinnedViewPreferences) Clone() PinnedViewPreferences {
	cp := p
	cp.CollapsedSections = slices.Clone(p.CollapsedSections)
	return cp
}

var (
	pinForbiddenSecretBearerRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	pinForbiddenSecretEnvRe    = regexp.MustCompile(`(?i)\b(DOROTHY_OWNER_TOKEN|DORO_OWNER_TOKEN|API_KEY|SECRET_KEY|ACCESS_TOKEN)\s*=\s*\S+`)
	pinForbiddenSecretAssignRe = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|secret|password|passwd|channel_token|grant_token|private_key)\s*[:=]\s*["']?[^\s"',;]{4,}["']?`)
	pinForbiddenTokenPrefixRe  = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|seg_[0-9a-f]{16,}|view_[0-9a-f]{16,}|reflex_[0-9a-f]{16,})`)
	pinForbiddenHTMLTagRe      = regexp.MustCompile(`(?i)<\s*(script|iframe|object|embed|html|body|style|form|img|svg)\b`)
)

// forbiddenPinJSONKeys are top-level or nested keys strictly disallowed in any
// pin persistence payload (GV-05 step 2: no temporary channels, credentials,
// full pages, sensitive inputs, or unsent drafts).
var forbiddenPinJSONKeys = map[string]bool{
	"channel_token":    true,
	"token":            true,
	"bearer_token":     true,
	"credentials":      true,
	"credential":       true,
	"secret":           true,
	"secrets":          true,
	"password":         true,
	"api_key":          true,
	"grant_token":      true,
	"raw_html":         true,
	"page_html":        true,
	"custom_html":      true,
	"full_page":        true,
	"unsent_draft":     true,
	"composer_draft":   true,
	"local_draft":      true,
	"pending_draft":    true,
	"sensitive_input":  true,
	"sensitive_inputs": true,
	"model_context":    true,
	"selection":        true,
	"selection_anchor": true,
	"view_id":          true,
	"nav_epoch":        true,
}

func containsForbiddenPinSecret(s string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	return pinForbiddenSecretBearerRe.MatchString(s) ||
		pinForbiddenSecretEnvRe.MatchString(s) ||
		pinForbiddenSecretAssignRe.MatchString(s) ||
		pinForbiddenTokenPrefixRe.MatchString(s) ||
		pinForbiddenHTMLTagRe.MatchString(s)
}

func validateSafePinText(field, val string, maxRunes int) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", nil
	}
	if len([]rune(trimmed)) > maxRunes {
		return "", fmt.Errorf("%s exceeds %d runes", field, maxRunes)
	}
	for _, r := range trimmed {
		if r == 0 || unicode.IsControl(r) {
			return "", fmt.Errorf("%s contains invalid control character", field)
		}
	}
	if containsForbiddenPinSecret(trimmed) {
		return "", fmt.Errorf("%s contains forbidden credential, token, or html content", field)
	}
	return trimmed, nil
}

// SanitizePinnedViewPreferences validates and normalizes allowlisted preferences,
// rejecting any credential, token, HTML/script, or oversized value fail-closed.
func SanitizePinnedViewPreferences(raw PinnedViewPreferences) (PinnedViewPreferences, error) {
	out := PinnedViewPreferences{
		SortAsc:     raw.SortAsc,
		ActiveTab:   raw.ActiveTab,
		CompactMode: raw.CompactMode,
	}
	if out.ActiveTab < 0 {
		return PinnedViewPreferences{}, fmt.Errorf("active_tab must be >= 0, got %d", out.ActiveTab)
	}
	if s := strings.TrimSpace(raw.SortColumn); s != "" {
		if !isSafeFieldName(s) {
			return PinnedViewPreferences{}, fmt.Errorf("invalid sort_column %q", s)
		}
		out.SortColumn = s
	}
	if s := strings.TrimSpace(raw.FilterColumn); s != "" {
		if !isSafeFieldName(s) {
			return PinnedViewPreferences{}, fmt.Errorf("invalid filter_column %q", s)
		}
		out.FilterColumn = s
	}
	fv, err := validateSafePinText("filter_value", raw.FilterValue, maxPinnedViewPrefStrRunes)
	if err != nil {
		return PinnedViewPreferences{}, err
	}
	out.FilterValue = fv

	if len(raw.CollapsedSections) > maxPinnedViewCollapsedSecs {
		return PinnedViewPreferences{}, fmt.Errorf("collapsed_sections exceeds %d entries", maxPinnedViewCollapsedSecs)
	}
	if len(raw.CollapsedSections) > 0 {
		seen := make(map[string]bool, len(raw.CollapsedSections))
		for _, sec := range raw.CollapsedSections {
			clean, err := validateSafePinText("collapsed_section", sec, 64)
			if err != nil {
				return PinnedViewPreferences{}, err
			}
			if clean != "" && !seen[clean] {
				seen[clean] = true
				out.CollapsedSections = append(out.CollapsedSections, clean)
			}
		}
	}
	return out, nil
}

// ValidatePinRawPayloadNoForbiddenKeys inspects raw JSON request parameters and
// rejects any payload attempting to persist temporary channels, credentials,
// full pages, sensitive inputs, selections, or unsent drafts (GV-05 step 2).
func ValidatePinRawPayloadNoForbiddenKeys(raw json.RawMessage) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return walkForbiddenPinJSON(generic, 0)
}

func walkForbiddenPinJSON(v any, depth int) error {
	if depth > 12 {
		return errors.New("pin payload nesting depth exceeded")
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			lk := strings.ToLower(strings.TrimSpace(k))
			if forbiddenPinJSONKeys[lk] {
				return fmt.Errorf("forbidden pin payload field %q", k)
			}
			if err := walkForbiddenPinJSON(child, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, el := range x {
			if err := walkForbiddenPinJSON(el, depth+1); err != nil {
				return err
			}
		}
	case string:
		if containsForbiddenPinSecret(x) {
			return errors.New("pin payload contains forbidden credential, token, or html content")
		}
	}
	return nil
}

// PinnedGeneratedViewEntry is a durable, workspace-scoped, reopenable shortcut
// pointing to a confirmed GeneratedView DefinitionRevision and immutable
// ResultSnapshot (GV-05, D169).
//
// Invariants:
//   - Identified strictly by (WorkspaceID, PinID) — never by Label.
//   - Dormant is always true at rest: zero background jobs, zero reflex rules,
//     zero schedules, zero long-term authorizations, zero WebView instances.
//   - QueryRef and RuleRefs are strictly non-granting (GrantsAuthority=false).
type PinnedGeneratedViewEntry struct {
	PinID           string                      `json:"pin_id"`
	WorkspaceID     string                      `json:"workspace_id"`
	DefinitionID    string                      `json:"definition_id"`
	PresentationRev int64                       `json:"presentation_rev"`
	SnapshotID      string                      `json:"snapshot_id"`
	SourceKey       GeneratedViewSourceKey      `json:"source_key"`
	Label           string                      `json:"label"`
	Order           int                         `json:"order"`
	Version         int64                       `json:"version"`
	TrustLevel      GeneratedViewTrustLevel     `json:"trust_level"`
	Capability      PinnedViewRefreshCapability `json:"capability"`
	ObservedAt      time.Time                   `json:"observed_at,omitempty"`
	RedactedSummary string                      `json:"redacted_summary,omitempty"`
	QueryRef        *PinnedViewQueryRef         `json:"query_ref,omitempty"`
	RuleRefs        []PinnedViewRuleNavRef      `json:"rule_refs,omitempty"`
	Preferences     PinnedViewPreferences       `json:"preferences,omitempty"`
	Dormant         bool                        `json:"dormant"`
	PinnedBy        string                      `json:"pinned_by,omitempty"`
	PinnedAt        time.Time                   `json:"pinned_at"`
	UpdatedAt       time.Time                   `json:"updated_at"`
}

// Clone returns a deep copy of PinnedGeneratedViewEntry.
func (e PinnedGeneratedViewEntry) Clone() PinnedGeneratedViewEntry {
	cp := e
	if e.QueryRef != nil {
		q := e.QueryRef.Clone()
		cp.QueryRef = &q
	}
	if len(e.RuleRefs) > 0 {
		cp.RuleRefs = make([]PinnedViewRuleNavRef, len(e.RuleRefs))
		for i, r := range e.RuleRefs {
			r.GrantsAuthority = false
			cp.RuleRefs[i] = r
		}
	}
	cp.Preferences = e.Preferences.Clone()
	cp.Dormant = true
	return cp
}

// StatusBadge returns the concise UI status label combining dormancy and capability.
func (e PinnedGeneratedViewEntry) StatusBadge() string {
	return fmt.Sprintf("%s · %s", PinnedViewDormancyLabel, e.Capability.CapabilityLabel())
}

// Validate checks structural, workspace-binding, and non-granting invariants.
func (e PinnedGeneratedViewEntry) Validate() error {
	if err := validateKeyComponent("pin_id", e.PinID); err != nil {
		return err
	}
	if err := validateKeyComponent("workspace_id", e.WorkspaceID); err != nil {
		return err
	}
	if err := validateKeyComponent("definition_id", e.DefinitionID); err != nil {
		return err
	}
	if e.PresentationRev < 1 {
		return fmt.Errorf("presentation_rev must be >= 1, got %d", e.PresentationRev)
	}
	if err := validateKeyComponent("snapshot_id", e.SnapshotID); err != nil {
		return err
	}
	if err := e.SourceKey.Validate(); err != nil {
		return fmt.Errorf("source_key: %w", err)
	}
	if e.SourceKey.WorkspaceID != e.WorkspaceID {
		return fmt.Errorf("workspace_id %q must match source_key.workspace_id %q", e.WorkspaceID, e.SourceKey.WorkspaceID)
	}
	lbl, err := validateSafePinText("label", e.Label, maxPinnedViewLabelRunes)
	if err != nil {
		return err
	}
	if lbl == "" {
		return errors.New("label is required")
	}
	if e.Order < 0 {
		return fmt.Errorf("order must be >= 0, got %d", e.Order)
	}
	if e.Version < 1 {
		return fmt.Errorf("version must be >= 1, got %d", e.Version)
	}
	switch e.Capability {
	case PinnedViewSnapshotOnly, PinnedViewRefreshable:
	default:
		return fmt.Errorf("invalid capability %q", e.Capability)
	}
	if e.QueryRef != nil {
		if err := e.QueryRef.Validate(); err != nil {
			return err
		}
	}
	if len(e.RuleRefs) > maxPinnedViewRuleNavRefs {
		return fmt.Errorf("rule_refs exceeds %d entries", maxPinnedViewRuleNavRefs)
	}
	for _, r := range e.RuleRefs {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	if _, err := SanitizePinnedViewPreferences(e.Preferences); err != nil {
		return fmt.Errorf("preferences: %w", err)
	}
	if !e.Dormant {
		return errors.New("pinned entry must remain dormant at rest")
	}
	return nil
}

// ValidatePinLabel validates and trims a user-supplied pin label.
func ValidatePinLabel(raw string) (string, error) {
	lbl, err := validateSafePinText("label", raw, maxPinnedViewLabelRunes)
	if err != nil {
		return "", err
	}
	if lbl == "" {
		return "", errors.New("label is required")
	}
	return lbl, nil
}

// PinnedViewVisibilityReport summarizes one pinned entry after startup/list
// local visibility inspection (zero queries, zero model turns, zero wakes).
type PinnedViewVisibilityReport struct {
	Entry             PinnedGeneratedViewEntry `json:"entry"`
	Availability      PinnedViewAvailability   `json:"availability"`
	Readable          bool                     `json:"readable"`
	Removable         bool                     `json:"removable"`
	Reason            string                   `json:"reason,omitempty"`
	StatusLabel       string                   `json:"status_label"`
	CapabilityLabel   string                   `json:"capability_label"`
	LinkedRuleIDs     []string                 `json:"linked_rule_ids,omitempty"`
	ActiveLinkedRules int                      `json:"active_linked_rules,omitempty"`
}

// ReopenedPinnedViewResult is the strictly offline, zero-execution payload
// returned when reopening a saved PinnedGeneratedViewEntry (GV-05-1, D169).
type ReopenedPinnedViewResult struct {
	Entry                 PinnedGeneratedViewEntry `json:"entry"`
	Resolved              ResolvedGeneratedView    `json:"resolved"`
	StatusLabel           string                   `json:"status_label"`
	CapabilityLabel       string                   `json:"capability_label"`
	ObservedAt            time.Time                `json:"observed_at"`
	ReadOnly              bool                     `json:"read_only"`
	Dormant               bool                     `json:"dormant"`
	OfflineReadable       bool                     `json:"offline_readable"`
	QueryExecuted         bool                     `json:"query_executed"`
	ToolExecuted          bool                     `json:"tool_executed"`
	ReflexExecuted        bool                     `json:"reflex_executed"`
	ModelTurns            int                      `json:"model_turns"`
	BackgroundJobsCreated int                      `json:"background_jobs_created"`
	RulesCreated          int                      `json:"rules_created"`
	NotificationsSent     int                      `json:"notifications_sent"`
}

// UnpinGeneratedViewResult proves unpinning only removes the shortcut entry and
// leaves historical messages and independently managed reflex rules intact.
type UnpinGeneratedViewResult struct {
	PinID             string   `json:"pin_id"`
	WorkspaceID       string   `json:"workspace_id"`
	DefinitionID      string   `json:"definition_id,omitempty"`
	Removed           bool     `json:"removed"`
	HistoryPreserved  bool     `json:"history_preserved"`
	RulesPreserved    bool     `json:"rules_preserved"`
	LinkedRuleIDs     []string `json:"linked_rule_ids,omitempty"`
	LinkedRulesNotice string   `json:"linked_rules_notice,omitempty"`
}

// OrphanViewCleanupReport summarizes orphan revision/snapshot GC while proving
// historical bindings, active pointers, pinned entries, and evidence are kept.
type OrphanViewCleanupReport struct {
	WorkspaceID            string   `json:"workspace_id,omitempty"`
	ProtectedDefinitionIDs []string `json:"protected_definition_ids,omitempty"`
	ProtectedRevisionKeys  []string `json:"protected_revision_keys,omitempty"`
	ProtectedSnapshotIDs   []string `json:"protected_snapshot_ids,omitempty"`
	DeletedRevisionKeys    []string `json:"deleted_revision_keys,omitempty"`
	DeletedSnapshotIDs     []string `json:"deleted_snapshot_ids,omitempty"`
	SkippedCount           int      `json:"skipped_count"`
}

// --- Managed Core Action Request Payloads for GV-05 ---

// ViewPinRequest requests pinning a confirmed GeneratedView in a workspace.
type ViewPinRequest struct {
	WorkspaceID     string                 `json:"workspace_id"`
	DefinitionID    string                 `json:"definition_id"`
	PresentationRev int64                  `json:"presentation_rev,omitempty"`
	SnapshotID      string                 `json:"snapshot_id,omitempty"`
	ViewerSegmentID string                 `json:"viewer_segment_id,omitempty"`
	Label           string                 `json:"label,omitempty"`
	Preferences     PinnedViewPreferences  `json:"preferences,omitempty"`
	RuleRefs        []PinnedViewRuleNavRef `json:"rule_refs,omitempty"`
	ExpectedVersion *int64                 `json:"expected_version,omitempty"`
}

// ViewPinListRequest requests local visibility inspection of pinned entries in a workspace.
type ViewPinListRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	ViewerSegmentID string `json:"viewer_segment_id,omitempty"`
}

// ViewPinRenameRequest updates a pinned entry's display label with optimistic CAS.
type ViewPinRenameRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	PinID           string `json:"pin_id"`
	Label           string `json:"label"`
	ExpectedVersion int64  `json:"expected_version"`
}

// ViewPinReorderRequest reorders pinned entries within one workspace with optional CAS.
type ViewPinReorderRequest struct {
	WorkspaceID      string           `json:"workspace_id"`
	OrderedPinIDs    []string         `json:"ordered_pin_ids"`
	ExpectedVersions map[string]int64 `json:"expected_versions,omitempty"`
}

// ViewUnpinRequest removes a pinned shortcut entry without touching history or reflex rules.
type ViewUnpinRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	PinID           string `json:"pin_id"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// ViewPinReopenRequest reopens a pinned entry strictly from local immutable storage.
type ViewPinReopenRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	PinID           string `json:"pin_id"`
	ViewerSegmentID string `json:"viewer_segment_id,omitempty"`
}

// ViewPinCleanupRequest cleans unreferenced orphan revisions/snapshots safely.
type ViewPinCleanupRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
}
