package model

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// GeneratedViewSchemaVersion is the current supported restricted layout and
// snapshot schema version for DeepUI Generated Views (GV-01, D166–D171).
const GeneratedViewSchemaVersion = 1

// IsSupportedGeneratedViewSchemaVersion reports whether v is a supported
// GeneratedView schema version. Unknown versions must fail closed and degrade.
func IsSupportedGeneratedViewSchemaVersion(v int) bool {
	return v == GeneratedViewSchemaVersion
}

// GeneratedViewTrustLevel distinguishes host/Core-verified factual snapshots
// from model-authored static cards and degraded fallbacks (D167, D170, GV-01).
// Models, pasted text, and external pages can never self-assign ViewTrustHostVerified.
type GeneratedViewTrustLevel string

const (
	ViewTrustModelStatic  GeneratedViewTrustLevel = "model_static"
	ViewTrustHostVerified GeneratedViewTrustLevel = "host_verified"
	ViewTrustDegraded     GeneratedViewTrustLevel = "degraded"
)

// SnapshotStatus captures the factual verification and lifecycle state of a
// GeneratedViewResultSnapshot.
type SnapshotStatus string

const (
	SnapshotStatusStatic   SnapshotStatus = "static"
	SnapshotStatusVerified SnapshotStatus = "verified"
	SnapshotStatusPartial  SnapshotStatus = "partial"
	SnapshotStatusStale    SnapshotStatus = "stale"
	SnapshotStatusDegraded SnapshotStatus = "degraded"
	SnapshotStatusRevoked  SnapshotStatus = "revoked"
)

// CoverageStatus summarizes how completely a snapshot observed its target scope.
type CoverageStatus string

const (
	CoverageComplete CoverageStatus = "complete"
	CoveragePartial  CoverageStatus = "partial"
	CoverageEmpty    CoverageStatus = "empty"
	CoverageUnknown  CoverageStatus = "unknown"
)

// GeneratedViewReadMode distinguishes immutable historical message reads from
// mutable active-pointer reads (D167, GV-01-1).
type GeneratedViewReadMode string

const (
	GeneratedViewReadHistorical GeneratedViewReadMode = "historical"
	GeneratedViewReadActive     GeneratedViewReadMode = "active"
)

// ProjectedNodeType is the closed allowlist of restricted node types emitted
// by internal/deepui projection for both native UI and side WebView renderers.
type ProjectedNodeType string

const (
	ProjectedNodeStack       ProjectedNodeType = "stack"
	ProjectedNodeRow         ProjectedNodeType = "row"
	ProjectedNodeTabs        ProjectedNodeType = "tabs"
	ProjectedNodeText        ProjectedNodeType = "text"
	ProjectedNodeCallout     ProjectedNodeType = "callout"
	ProjectedNodeBadge       ProjectedNodeType = "badge"
	ProjectedNodeMetric      ProjectedNodeType = "metric"
	ProjectedNodeProgress    ProjectedNodeType = "progress"
	ProjectedNodeTable       ProjectedNodeType = "table"
	ProjectedNodeSteps       ProjectedNodeType = "steps"
	ProjectedNodeSlider      ProjectedNodeType = "slider"
	ProjectedNodeNumber      ProjectedNodeType = "number"
	ProjectedNodeChoice      ProjectedNodeType = "choice"
	ProjectedNodeToggle      ProjectedNodeType = "toggle"
	ProjectedNodeInput       ProjectedNodeType = "input"
	ProjectedNodeOptions     ProjectedNodeType = "options"
	ProjectedNodeSubmit      ProjectedNodeType = "submit"
	ProjectedNodePlaceholder ProjectedNodeType = "placeholder"
)

// IsAllowedProjectedNodeType reports whether t belongs to the closed GV-01
// restricted node type set.
func IsAllowedProjectedNodeType(t ProjectedNodeType) bool {
	switch t {
	case ProjectedNodeStack, ProjectedNodeRow, ProjectedNodeTabs,
		ProjectedNodeText, ProjectedNodeCallout, ProjectedNodeBadge,
		ProjectedNodeMetric, ProjectedNodeProgress, ProjectedNodeTable,
		ProjectedNodeSteps, ProjectedNodeSlider, ProjectedNodeNumber,
		ProjectedNodeChoice, ProjectedNodeToggle, ProjectedNodeInput,
		ProjectedNodeOptions, ProjectedNodeSubmit, ProjectedNodePlaceholder:
		return true
	default:
		return false
	}
}

// ControlValueKind identifies the typed value domain of an interactive control.
type ControlValueKind string

const (
	ControlValueNumber     ControlValueKind = "number"
	ControlValueString     ControlValueKind = "string"
	ControlValueBool       ControlValueKind = "bool"
	ControlValueStringList ControlValueKind = "string_list"
	ControlValueAction     ControlValueKind = "action"
)

// ProjectedValueKind discriminates ProjectedValue in the wire-safe JSON contract.
type ProjectedValueKind string

const (
	ProjectedValNull   ProjectedValueKind = "null"
	ProjectedValNumber ProjectedValueKind = "number"
	ProjectedValString ProjectedValueKind = "string"
	ProjectedValBool   ProjectedValueKind = "bool"
	ProjectedValList   ProjectedValueKind = "list"
)

// ProjectedValue is a JSON-serializable typed scalar or list value computed by Go
// so native UI and WebView renderers display identical values and formatting.
type ProjectedValue struct {
	Kind    ProjectedValueKind `json:"kind"`
	Num     *float64           `json:"num,omitempty"`
	Str     string             `json:"str,omitempty"`
	Bool    *bool              `json:"bool,omitempty"`
	List    []ProjectedValue   `json:"list,omitempty"`
	Display string             `json:"display,omitempty"`
}

func ProjectedNull() ProjectedValue {
	return ProjectedValue{Kind: ProjectedValNull}
}

func ProjectedNumber(n float64, display string) ProjectedValue {
	v := n
	if display == "" {
		display = strconv.FormatFloat(n, 'f', -1, 64)
	}
	return ProjectedValue{Kind: ProjectedValNumber, Num: &v, Display: display}
}

func ProjectedString(s string) ProjectedValue {
	return ProjectedValue{Kind: ProjectedValString, Str: s, Display: s}
}

func ProjectedBool(b bool) ProjectedValue {
	v := b
	return ProjectedValue{Kind: ProjectedValBool, Bool: &v, Display: strconv.FormatBool(b)}
}

func ProjectedList(items ...ProjectedValue) ProjectedValue {
	cloned := make([]ProjectedValue, len(items))
	parts := make([]string, len(items))
	for i, it := range items {
		cloned[i] = it.Clone()
		parts[i] = it.Display
		if parts[i] == "" && it.Kind == ProjectedValString {
			parts[i] = it.Str
		}
	}
	return ProjectedValue{
		Kind:    ProjectedValList,
		List:    cloned,
		Display: strings.Join(parts, ", "),
	}
}

// Clone returns a deep copy of ProjectedValue.
func (v ProjectedValue) Clone() ProjectedValue {
	out := v
	if v.Num != nil {
		n := *v.Num
		out.Num = &n
	}
	if v.Bool != nil {
		b := *v.Bool
		out.Bool = &b
	}
	if v.List != nil {
		out.List = make([]ProjectedValue, len(v.List))
		for i, it := range v.List {
			out.List[i] = it.Clone()
		}
	}
	return out
}

const maxKeyComponentBytes = 128

func validateKeyComponent(name, val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return fmt.Errorf("%s is required", name)
	}
	if trimmed != val {
		return fmt.Errorf("%s must not have leading or trailing whitespace", name)
	}
	if len(val) > maxKeyComponentBytes {
		return fmt.Errorf("%s exceeds %d bytes", name, maxKeyComponentBytes)
	}
	for _, r := range val {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%s contains invalid control character", name)
		}
	}
	return nil
}

// encodeCanonicalParts builds an unambiguous length-prefixed canonical key so
// separator characters inside any component can never cause cross-scope collisions.
func encodeCanonicalParts(prefix string, parts ...string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, p := range parts {
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

// GeneratedViewSourceKey uniquely locates one finalized DeepUI card block by
// (workspace, segment, message, block) — never by display title (D167, D169, GV-01-1).
type GeneratedViewSourceKey struct {
	WorkspaceID string `json:"workspace_id"`
	SegmentID   string `json:"segment_id"`
	MessageID   string `json:"message_id"`
	BlockID     string `json:"block_id"`
}

// Validate checks that all 4 provenance coordinates are present and well-formed.
func (k GeneratedViewSourceKey) Validate() error {
	if err := validateKeyComponent("workspace_id", k.WorkspaceID); err != nil {
		return err
	}
	if err := validateKeyComponent("segment_id", k.SegmentID); err != nil {
		return err
	}
	if err := validateKeyComponent("message_id", k.MessageID); err != nil {
		return err
	}
	if err := validateKeyComponent("block_id", k.BlockID); err != nil {
		return err
	}
	return nil
}

// CanonicalKey returns a collision-free storage key for this SourceKey.
func (k GeneratedViewSourceKey) CanonicalKey() string {
	return encodeCanonicalParts("gvsrc", k.WorkspaceID, k.SegmentID, k.MessageID, k.BlockID)
}

// Equal reports exact structural equality between two source keys.
func (k GeneratedViewSourceKey) Equal(other GeneratedViewSourceKey) bool {
	return k.WorkspaceID == other.WorkspaceID &&
		k.SegmentID == other.SegmentID &&
		k.MessageID == other.MessageID &&
		k.BlockID == other.BlockID
}

// GeneratedViewStreamKey uniquely locates an in-flight streaming DeepUI card by
// (workspace, segment, turn, block_index). On completion it migrates at most once
// to a finalized GeneratedViewSourceKey (D167, GV-01, GV-02).
type GeneratedViewStreamKey struct {
	WorkspaceID string `json:"workspace_id"`
	SegmentID   string `json:"segment_id"`
	TurnID      string `json:"turn_id"`
	BlockIndex  int    `json:"block_index"`
}

// Validate checks that the streaming key coordinates are valid and non-negative.
func (k GeneratedViewStreamKey) Validate() error {
	if err := validateKeyComponent("workspace_id", k.WorkspaceID); err != nil {
		return err
	}
	if err := validateKeyComponent("segment_id", k.SegmentID); err != nil {
		return err
	}
	if err := validateKeyComponent("turn_id", k.TurnID); err != nil {
		return err
	}
	if k.BlockIndex < 0 {
		return fmt.Errorf("block_index must be >= 0, got %d", k.BlockIndex)
	}
	return nil
}

// CanonicalKey returns a collision-free storage key for this streaming key.
func (k GeneratedViewStreamKey) CanonicalKey() string {
	return encodeCanonicalParts("gvstream", k.WorkspaceID, k.SegmentID, k.TurnID, strconv.Itoa(k.BlockIndex))
}

// GeneratedViewStreamMigration records the single one-time transition from a
// streaming provisional key to a finalized message source key.
type GeneratedViewStreamMigration struct {
	StreamKey      GeneratedViewStreamKey `json:"stream_key"`
	FinalSourceKey GeneratedViewSourceKey `json:"final_source_key"`
	DefinitionID   string                 `json:"definition_id"`
	MigratedAt     time.Time              `json:"migrated_at"`
}

// GeneratedViewProvenance captures host-assigned origin and caller attribution
// metadata for a DeepUI generated view.
type GeneratedViewProvenance struct {
	SourceKey     GeneratedViewSourceKey  `json:"source_key"`
	StreamKey     *GeneratedViewStreamKey `json:"stream_key,omitempty"`
	CallerKind    CallerKind              `json:"caller_kind,omitempty"`
	CallerID      string                  `json:"caller_id,omitempty"`
	ActionSource  string                  `json:"action_source,omitempty"`
	ToolCallID    string                  `json:"tool_call_id,omitempty"`
	TrustLevel    GeneratedViewTrustLevel `json:"trust_level"`
	DegradeReason string                  `json:"degrade_reason,omitempty"`
	CreatedAt     time.Time               `json:"created_at"`
}

// Validate ensures provenance coordinates and trust enum are valid.
func (p GeneratedViewProvenance) Validate() error {
	if err := p.SourceKey.Validate(); err != nil {
		return fmt.Errorf("source_key: %w", err)
	}
	if p.StreamKey != nil {
		if err := p.StreamKey.Validate(); err != nil {
			return fmt.Errorf("stream_key: %w", err)
		}
		if p.StreamKey.WorkspaceID != p.SourceKey.WorkspaceID || p.StreamKey.SegmentID != p.SourceKey.SegmentID {
			return errors.New("stream_key workspace_id/segment_id must match source_key")
		}
	}
	switch p.TrustLevel {
	case "", ViewTrustModelStatic, ViewTrustHostVerified, ViewTrustDegraded:
	default:
		return fmt.Errorf("invalid trust_level %q", p.TrustLevel)
	}
	return nil
}

// SanitizeUntrustedProvenance strips any model-supplied or untrusted trust
// escalation claims, returning provenance bound strictly to host-verified source
// coordinates with ViewTrustModelStatic.
func SanitizeUntrustedProvenance(hostSource GeneratedViewSourceKey, raw GeneratedViewProvenance, now time.Time) GeneratedViewProvenance {
	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	out := GeneratedViewProvenance{
		SourceKey:    hostSource,
		CallerKind:   raw.CallerKind,
		CallerID:     strings.TrimSpace(raw.CallerID),
		ActionSource: strings.TrimSpace(raw.ActionSource),
		ToolCallID:   strings.TrimSpace(raw.ToolCallID),
		TrustLevel:   ViewTrustModelStatic,
		CreatedAt:    ts,
	}
	if raw.StreamKey != nil && raw.StreamKey.Validate() == nil &&
		raw.StreamKey.WorkspaceID == hostSource.WorkspaceID &&
		raw.StreamKey.SegmentID == hostSource.SegmentID {
		sk := *raw.StreamKey
		out.StreamKey = &sk
	}
	return out
}

// ControlConstraint defines the static validation boundaries of a projected control.
type ControlConstraint struct {
	Min           *float64 `json:"min,omitempty"`
	Max           *float64 `json:"max,omitempty"`
	Step          *float64 `json:"step,omitempty"`
	MaxLength     int      `json:"max_length,omitempty"`
	Multi         bool     `json:"multi,omitempty"`
	AllowCustom   bool     `json:"allow_custom,omitempty"`
	ReadOnly      bool     `json:"read_only,omitempty"`
	AllowedValues []string `json:"allowed_values,omitempty"`
	SemanticKey   string   `json:"semantic_key,omitempty"`
}

// ValidateValue verifies that user-provided value v satisfies kind and constraint bounds.
func (c ControlConstraint) ValidateValue(kind ControlValueKind, v ProjectedValue) error {
	if c.ReadOnly {
		return errors.New("control is read-only")
	}
	switch kind {
	case ControlValueNumber:
		if v.Kind != ProjectedValNumber || v.Num == nil {
			return fmt.Errorf("expected number value, got %q", v.Kind)
		}
		n := *v.Num
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return errors.New("number value must be finite")
		}
		if c.Min != nil && n < *c.Min {
			return fmt.Errorf("value %v is below min %v", n, *c.Min)
		}
		if c.Max != nil && n > *c.Max {
			return fmt.Errorf("value %v exceeds max %v", n, *c.Max)
		}
		return nil
	case ControlValueBool:
		if v.Kind != ProjectedValBool || v.Bool == nil {
			return fmt.Errorf("expected bool value, got %q", v.Kind)
		}
		return nil
	case ControlValueString:
		if v.Kind != ProjectedValString {
			return fmt.Errorf("expected string value, got %q", v.Kind)
		}
		if c.MaxLength > 0 && len([]rune(v.Str)) > c.MaxLength {
			return fmt.Errorf("string length exceeds max_length %d", c.MaxLength)
		}
		if len(c.AllowedValues) > 0 && !c.AllowCustom && !slices.Contains(c.AllowedValues, v.Str) {
			return fmt.Errorf("value %q is not in allowed options", v.Str)
		}
		return nil
	case ControlValueStringList:
		if v.Kind != ProjectedValList {
			return fmt.Errorf("expected list value, got %q", v.Kind)
		}
		for _, item := range v.List {
			if item.Kind != ProjectedValString {
				return fmt.Errorf("expected string list item, got %q", item.Kind)
			}
			if len(c.AllowedValues) > 0 && !c.AllowCustom && !slices.Contains(c.AllowedValues, item.Str) {
				return fmt.Errorf("list item %q is not in allowed options", item.Str)
			}
		}
		return nil
	case ControlValueAction:
		return nil
	default:
		return fmt.Errorf("unsupported control value kind %q", kind)
	}
}

// ControlDescriptor declares a projected interactive control's identity, type,
// default value, and validation constraints. Stable controls derive ControlID
// from a declared variable or explicit id; anonymous controls have Stable=false
// and only carry an EphemeralID valid within the current presentation revision.
type ControlDescriptor struct {
	ControlID    string            `json:"control_id,omitempty"`
	EphemeralID  string            `json:"ephemeral_id,omitempty"`
	Stable       bool              `json:"stable"`
	NodeType     ProjectedNodeType `json:"node_type"`
	Label        string            `json:"label,omitempty"`
	ValueKind    ControlValueKind  `json:"value_kind"`
	DefaultValue ProjectedValue    `json:"default_value"`
	Constraint   ControlConstraint `json:"constraint,omitempty"`
}

// EffectiveID returns ControlID for stable controls, or EphemeralID otherwise.
func (d ControlDescriptor) EffectiveID() string {
	if d.Stable && d.ControlID != "" {
		return d.ControlID
	}
	return d.EphemeralID
}

// CompatibleWith determines deterministically whether a user-edited state from
// control d may be preserved onto control next across streaming completion or
// presentation revision (GV-02, GV-04, PR #89 review note #3).
func (d ControlDescriptor) CompatibleWith(next ControlDescriptor) (bool, string) {
	if !d.Stable || !next.Stable {
		return false, "anonymous_control_not_portable"
	}
	if d.ControlID == "" || d.ControlID != next.ControlID {
		return false, "control_id_mismatch"
	}
	if d.NodeType != next.NodeType {
		return false, "node_type_changed"
	}
	if d.ValueKind != next.ValueKind {
		return false, "value_kind_changed"
	}
	if d.Constraint.Multi != next.Constraint.Multi {
		return false, "multi_select_mode_changed"
	}
	if (d.Constraint.SemanticKey != "" || next.Constraint.SemanticKey != "") &&
		d.Constraint.SemanticKey != next.Constraint.SemanticKey {
		return false, "semantic_key_changed"
	}
	if next.Constraint.ReadOnly {
		return false, "control_became_read_only"
	}
	return true, ""
}

// ValidateValue validates a typed control input against this descriptor.
func (d ControlDescriptor) ValidateValue(v ProjectedValue) error {
	return d.Constraint.ValidateValue(d.ValueKind, v)
}

// ProjectedOption is a normalized option in a Choice or Options control.
type ProjectedOption struct {
	Label       string         `json:"label"`
	Value       ProjectedValue `json:"value"`
	Description string         `json:"description,omitempty"`
}

// ProjectedTableColumn defines one table column with optional formatting and
// local filter/sort capabilities.
type ProjectedTableColumn struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Format     string `json:"format,omitempty"`
	Currency   string `json:"currency,omitempty"`
	Filterable bool   `json:"filterable,omitempty"`
	Sortable   bool   `json:"sortable,omitempty"`
}

// ProjectedTableCell is one evaluated cell in a ProjectedTableRow.
// Unknown is set explicitly when a value or formula is missing/unresolved so
// renderers never silently substitute zero.
type ProjectedTableCell struct {
	Value     ProjectedValue `json:"value"`
	Unknown   bool           `json:"unknown,omitempty"`
	BadgeText string         `json:"badge_text,omitempty"`
	BadgeTone string         `json:"badge_tone,omitempty"`
}

// ProjectedTableRow is one row of a projected table with an optional stable
// RowID and ObjectRef for row selection and dialogue referencing (GV-04).
type ProjectedTableRow struct {
	RowID     string                  `json:"row_id"`
	ObjectRef *GeneratedViewObjectRef `json:"object_ref,omitempty"`
	Cells     []ProjectedTableCell    `json:"cells"`
}

// ProjectedStepItem is a restricted step entry without arbitrary URLs or scripts.
type ProjectedStepItem struct {
	Label  string `json:"label"`
	Status string `json:"status,omitempty"`
	Detail string `json:"detail,omitempty"`
	Time   string `json:"time,omitempty"`
}

// ProjectedPlaceholder represents an unresolved streaming slot.
type ProjectedPlaceholder struct {
	Expect   ProjectedNodeType `json:"expect,omitempty"`
	Awaiting []string          `json:"awaiting,omitempty"`
}

// ProjectedNode is a single sanitized, evaluated, wire-safe UI node shared by
// native Go UI and WebView renderers. It carries zero raw HTML, IPC endpoints,
// scripts, executable commands, or arbitrary resource paths.
type ProjectedNode struct {
	NodeID            string                 `json:"node_id"`
	StableID          bool                   `json:"stable_id"`
	Type              ProjectedNodeType      `json:"type"`
	Label             string                 `json:"label,omitempty"`
	Text              string                 `json:"text,omitempty"`
	Tone              string                 `json:"tone,omitempty"`
	Caption           string                 `json:"caption,omitempty"`
	Unit              string                 `json:"unit,omitempty"`
	Value             *ProjectedValue        `json:"value,omitempty"`
	Delta             *ProjectedValue        `json:"delta,omitempty"`
	DeltaLabel        string                 `json:"delta_label,omitempty"`
	DeltaTone         string                 `json:"delta_tone,omitempty"`
	Target            *ProjectedValue        `json:"target,omitempty"`
	Percent           *ProjectedValue        `json:"percent,omitempty"`
	Max               *ProjectedValue        `json:"max,omitempty"`
	ValueLabel        string                 `json:"value_label,omitempty"`
	Unknown           bool                   `json:"unknown,omitempty"`
	Control           *ControlDescriptor     `json:"control,omitempty"`
	Options           []ProjectedOption      `json:"options,omitempty"`
	Columns           []ProjectedTableColumn `json:"columns,omitempty"`
	Rows              []ProjectedTableRow    `json:"rows,omitempty"`
	Sortable          bool                   `json:"sortable,omitempty"`
	Filterable        bool                   `json:"filterable,omitempty"`
	FreezeFirstColumn bool                   `json:"freeze_first_column,omitempty"`
	HighlightRows     []int                  `json:"highlight_rows,omitempty"`
	StepItems         []ProjectedStepItem    `json:"step_items,omitempty"`
	Collapsible       bool                   `json:"collapsible,omitempty"`
	Children          []ProjectedNode        `json:"children,omitempty"`
	Placeholder       *ProjectedPlaceholder  `json:"placeholder,omitempty"`
}

// FieldMapping binds a view slot or table column to an approved data field name.
type FieldMapping struct {
	SlotID      string `json:"slot_id"`
	ColumnKey   string `json:"column_key,omitempty"`
	SourceField string `json:"source_field"`
	Label       string `json:"label,omitempty"`
	Format      string `json:"format,omitempty"`
}

// LayoutStats records measured complexity counters enforced during projection.
type LayoutStats struct {
	SourceBytes      int `json:"source_bytes"`
	Statements       int `json:"statements"`
	NodeCount        int `json:"node_count"`
	MaxDepth         int `json:"max_depth"`
	TableCount       int `json:"table_count"`
	MaxTableRows     int `json:"max_table_rows"`
	MaxTableCols     int `json:"max_table_cols"`
	TableCells       int `json:"table_cells"`
	FormulaCount     int `json:"formula_count"`
	FormulaEvalSteps int `json:"formula_eval_steps"`
}

// NormalizedViewLayout is the restricted, evaluated presentation tree stored in
// a GeneratedViewDefinitionRevision and consumed identically by both renderers.
type NormalizedViewLayout struct {
	SchemaVersion   int                 `json:"schema_version"`
	Title           string              `json:"title,omitempty"`
	Root            *ProjectedNode      `json:"root,omitempty"`
	Controls        []ControlDescriptor `json:"controls,omitempty"`
	FieldMappings   []FieldMapping      `json:"field_mappings,omitempty"`
	RedactedSummary string              `json:"redacted_summary"`
	Degraded        bool                `json:"degraded,omitempty"`
	DegradeReasons  []string            `json:"degrade_reasons,omitempty"`
	Stats           LayoutStats         `json:"stats"`
}

// Validate checks schema version and closed-set node types recursively.
func (l NormalizedViewLayout) Validate() error {
	if !IsSupportedGeneratedViewSchemaVersion(l.SchemaVersion) {
		return fmt.Errorf("unsupported schema_version %d", l.SchemaVersion)
	}
	if l.Root != nil {
		if err := validateProjectedNode(l.Root); err != nil {
			return err
		}
	}
	return nil
}

func validateProjectedNode(n *ProjectedNode) error {
	if !IsAllowedProjectedNodeType(n.Type) {
		return fmt.Errorf("disallowed projected node type %q", n.Type)
	}
	for i := range n.Children {
		if err := validateProjectedNode(&n.Children[i]); err != nil {
			return err
		}
	}
	return nil
}

// GeneratedViewDefinitionRevision is one immutable presentation revision under
// a stable host-assigned DefinitionID. Creating a new presentation revision
// never mutates any factual ResultSnapshot or historical message binding (D167).
type GeneratedViewDefinitionRevision struct {
	DefinitionID    string                  `json:"definition_id"`
	Revision        int64                   `json:"revision"`
	SchemaVersion   int                     `json:"schema_version"`
	SourceKey       GeneratedViewSourceKey  `json:"source_key"`
	Provenance      GeneratedViewProvenance `json:"provenance"`
	RawSource       string                  `json:"raw_source,omitempty"`
	Layout          NormalizedViewLayout    `json:"layout"`
	ControlIDs      []string                `json:"control_ids,omitempty"`
	FieldMappings   []FieldMapping          `json:"field_mappings,omitempty"`
	RedactedSummary string                  `json:"redacted_summary"`
	ParentRevision  int64                   `json:"parent_revision,omitempty"`
	ChangeSummary   string                  `json:"change_summary,omitempty"`
	CreatedBy       string                  `json:"created_by,omitempty"`
	CreatedAt       time.Time               `json:"created_at"`
}

// Validate checks structural invariants of a persisted presentation revision.
func (r GeneratedViewDefinitionRevision) Validate() error {
	if err := validateKeyComponent("definition_id", r.DefinitionID); err != nil {
		return err
	}
	if r.Revision < 1 {
		return fmt.Errorf("revision must be >= 1, got %d", r.Revision)
	}
	if !IsSupportedGeneratedViewSchemaVersion(r.SchemaVersion) {
		return fmt.Errorf("unsupported schema_version %d", r.SchemaVersion)
	}
	if err := r.SourceKey.Validate(); err != nil {
		return fmt.Errorf("source_key: %w", err)
	}
	if err := r.Provenance.Validate(); err != nil {
		return fmt.Errorf("provenance: %w", err)
	}
	if !r.Provenance.SourceKey.Equal(r.SourceKey) {
		return errors.New("provenance.source_key must match source_key")
	}
	if err := r.Layout.Validate(); err != nil {
		return fmt.Errorf("layout: %w", err)
	}
	if r.Layout.SchemaVersion != r.SchemaVersion {
		return fmt.Errorf("layout.schema_version %d does not match revision schema_version %d", r.Layout.SchemaVersion, r.SchemaVersion)
	}
	return nil
}

// SnapshotCoverage describes the exact observed scope, counts, and coverage gaps
// of a ResultSnapshot (D170, GV-01).
type SnapshotCoverage struct {
	Status         CoverageStatus `json:"status"`
	WorkspaceID    string         `json:"workspace_id,omitempty"`
	WindowLabel    string         `json:"window_label,omitempty"`
	WindowStart    *time.Time     `json:"window_start,omitempty"`
	WindowEnd      *time.Time     `json:"window_end,omitempty"`
	ScannedRecords int            `json:"scanned_records"`
	MatchedRecords int            `json:"matched_records"`
	TotalKnown     int            `json:"total_known"`
	UnknownCount   int            `json:"unknown_count,omitempty"`
	PagesRead      int            `json:"pages_read,omitempty"`
	MissingPages   []int          `json:"missing_pages,omitempty"`
	Gaps           []string       `json:"gaps,omitempty"`
}

// CoverageFromReflex translates a temporary reflex ReflexCoverage into a
// SnapshotCoverage without hiding gaps or faking missing records as zero.
func CoverageFromReflex(rc ReflexCoverage, workspaceID, windowLabel string) SnapshotCoverage {
	status := CoverageUnknown
	switch {
	case rc.Incomplete || len(rc.MissingPages) > 0 || len(rc.Gaps) > 0:
		status = CoveragePartial
	case rc.Empty:
		status = CoverageEmpty
	case rc.Complete:
		status = CoverageComplete
	}
	return SnapshotCoverage{
		Status:         status,
		WorkspaceID:    strings.TrimSpace(workspaceID),
		WindowLabel:    strings.TrimSpace(windowLabel),
		ScannedRecords: rc.ScannedRecords,
		MatchedRecords: rc.MatchedRecords,
		TotalKnown:     rc.TotalKnown,
		UnknownCount:   rc.UnknownCount,
		PagesRead:      rc.PagesRead,
		MissingPages:   slices.Clone(rc.MissingPages),
		Gaps:           slices.Clone(rc.Gaps),
	}
}

// GeneratedViewObjectRef references one business object (and optional version,
// attempt, and field) observed in a snapshot or selected in a table row (D168).
type GeneratedViewObjectRef struct {
	ObjectKind    string `json:"object_kind"`
	ObjectID      string `json:"object_id"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
	ObjectVersion int64  `json:"object_version,omitempty"`
	AttemptID     string `json:"attempt_id,omitempty"`
	AttemptNo     int    `json:"attempt_no,omitempty"`
	Field         string `json:"field,omitempty"`
}

// SnapshotBindingSpec records the verified read-only binding metadata attached
// to a snapshot. Execution/refresh wiring is implemented in GV-06; GV-01 only
// models and validates the binding contract.
type SnapshotBindingSpec struct {
	ActionName        ActionName `json:"action_name"`
	SourceExecutionID string     `json:"source_execution_id"`
	ResultStepID      string     `json:"result_step_id"`
	AllowedFields     []string   `json:"allowed_fields,omitempty"`
	Refreshable       bool       `json:"refreshable"`
	StatusFilter      string     `json:"status_filter,omitempty"`
	WindowDays        int        `json:"window_days,omitempty"`
	TimeField         string     `json:"time_field,omitempty"`
	GroupBy           string     `json:"group_by,omitempty"`
	UnknownLabel      string     `json:"unknown_label,omitempty"`
}

// GeneratedViewResultSnapshot is an immutable factual snapshot associated with
// a GeneratedView DefinitionID. Historical messages bind to their original
// SnapshotID and remain readable offline without re-executing queries (D167, D170).
type GeneratedViewResultSnapshot struct {
	SnapshotID                string                      `json:"snapshot_id"`
	DefinitionID              string                      `json:"definition_id"`
	CompatiblePresentationRev int64                       `json:"compatible_presentation_rev"`
	SourceKey                 GeneratedViewSourceKey      `json:"source_key"`
	TrustLevel                GeneratedViewTrustLevel     `json:"trust_level"`
	Status                    SnapshotStatus              `json:"status"`
	SourceExecutionID         string                      `json:"source_execution_id,omitempty"`
	Binding                   *SnapshotBindingSpec        `json:"binding,omitempty"`
	Objects                   []GeneratedViewObjectRef    `json:"objects,omitempty"`
	ObservedAt                time.Time                   `json:"observed_at"`
	Coverage                  SnapshotCoverage            `json:"coverage"`
	ApprovedFields            []string                    `json:"approved_fields,omitempty"`
	ProjectedRows             []map[string]ProjectedValue `json:"projected_rows,omitempty"`
	SummaryMetrics            map[string]ProjectedValue   `json:"summary_metrics,omitempty"`
	DegradeReason             string                      `json:"degrade_reason,omitempty"`
	CreatedAt                 time.Time                   `json:"created_at"`
}

// IsVerified reports whether this snapshot carries a host/Core-verified factual
// badge backed by an execution ID (never true for static model cards).
func (s GeneratedViewResultSnapshot) IsVerified() bool {
	return s.TrustLevel == ViewTrustHostVerified &&
		(s.Status == SnapshotStatusVerified || s.Status == SnapshotStatusPartial) &&
		strings.TrimSpace(s.SourceExecutionID) != ""
}

// IsRefreshable reports whether this snapshot has a verified read-only binding
// eligible for manual refresh in GV-06. Static cards always return false.
func (s GeneratedViewResultSnapshot) IsRefreshable() bool {
	if !s.IsVerified() || s.Binding == nil || !s.Binding.Refreshable {
		return false
	}
	spec, ok := LookupActionSpec(s.Binding.ActionName)
	return ok && !spec.Mutating
}

// Validate checks internal consistency of a ResultSnapshot.
func (s GeneratedViewResultSnapshot) Validate() error {
	if err := validateKeyComponent("snapshot_id", s.SnapshotID); err != nil {
		return err
	}
	if err := validateKeyComponent("definition_id", s.DefinitionID); err != nil {
		return err
	}
	if s.CompatiblePresentationRev < 1 {
		return fmt.Errorf("compatible_presentation_rev must be >= 1, got %d", s.CompatiblePresentationRev)
	}
	if err := s.SourceKey.Validate(); err != nil {
		return fmt.Errorf("source_key: %w", err)
	}
	switch s.TrustLevel {
	case ViewTrustModelStatic, ViewTrustHostVerified, ViewTrustDegraded:
	default:
		return fmt.Errorf("invalid trust_level %q", s.TrustLevel)
	}
	switch s.Status {
	case SnapshotStatusStatic, SnapshotStatusVerified, SnapshotStatusPartial,
		SnapshotStatusStale, SnapshotStatusDegraded, SnapshotStatusRevoked:
	default:
		return fmt.Errorf("invalid snapshot status %q", s.Status)
	}
	if s.TrustLevel == ViewTrustHostVerified {
		if strings.TrimSpace(s.SourceExecutionID) == "" {
			return errors.New("host_verified snapshot requires source_execution_id")
		}
		if s.Binding == nil || strings.TrimSpace(s.Binding.SourceExecutionID) != strings.TrimSpace(s.SourceExecutionID) {
			return errors.New("host_verified snapshot requires matching binding spec")
		}
		spec, ok := LookupActionSpec(s.Binding.ActionName)
		if !ok || spec.Mutating {
			return fmt.Errorf("host_verified snapshot binding action %q must be a registered read-only action", s.Binding.ActionName)
		}
	} else {
		if s.Status == SnapshotStatusVerified || s.Status == SnapshotStatusPartial {
			return errors.New("non-verified trust_level cannot carry verified or partial status")
		}
		if s.Binding != nil && s.Binding.Refreshable {
			return errors.New("non-verified snapshot cannot be refreshable")
		}
	}
	return nil
}

// GeneratedViewSnapshotRef is a compact immutable reference to one specific
// (definition, presentation_rev, snapshot) tuple used by historical messages,
// frozen dialogue references (GV-04), and pinned entries (GV-05).
type GeneratedViewSnapshotRef struct {
	DefinitionID    string                  `json:"definition_id"`
	PresentationRev int64                   `json:"presentation_rev"`
	SnapshotID      string                  `json:"snapshot_id"`
	SourceKey       GeneratedViewSourceKey  `json:"source_key"`
	TrustLevel      GeneratedViewTrustLevel `json:"trust_level"`
	ObservedAt      time.Time               `json:"observed_at"`
}

// SnapshotRef builds a compact reference from a snapshot and presentation revision.
func (s GeneratedViewResultSnapshot) SnapshotRef(presentationRev int64) GeneratedViewSnapshotRef {
	if presentationRev < 1 {
		presentationRev = s.CompatiblePresentationRev
	}
	return GeneratedViewSnapshotRef{
		DefinitionID:    s.DefinitionID,
		PresentationRev: presentationRev,
		SnapshotID:      s.SnapshotID,
		SourceKey:       s.SourceKey,
		TrustLevel:      s.TrustLevel,
		ObservedAt:      s.ObservedAt,
	}
}

// GeneratedViewMessageBinding is the IMMUTABLE historical anchor connecting a
// message block's SourceKey to the exact initial PresentationRev and SnapshotID
// displayed when that message was finalized (D167, GV-01-1).
type GeneratedViewMessageBinding struct {
	SourceKey               GeneratedViewSourceKey `json:"source_key"`
	DefinitionID            string                 `json:"definition_id"`
	OriginalPresentationRev int64                  `json:"original_presentation_rev"`
	OriginalSnapshotID      string                 `json:"original_snapshot_id"`
	CreatedAt               time.Time              `json:"created_at"`
}

// GeneratedViewActivePointer is the mutable active-version pointer for a
// DefinitionID, protected by optimistic CAS via PointerVersion (D167, GV-01, GV-04).
// Updating this pointer NEVER mutates GeneratedViewMessageBinding or historical snapshots.
type GeneratedViewActivePointer struct {
	DefinitionID          string                 `json:"definition_id"`
	SourceKey             GeneratedViewSourceKey `json:"source_key"`
	ActivePresentationRev int64                  `json:"active_presentation_rev"`
	ActiveSnapshotID      string                 `json:"active_snapshot_id"`
	LatestPresentationRev int64                  `json:"latest_presentation_rev"`
	PointerVersion        int64                  `json:"pointer_version"`
	UpdatedAt             time.Time              `json:"updated_at"`
}

// GeneratedViewInstance represents a short-lived client/page view instance
// (in-memory on client; reopened views always receive a new ViewInstanceID and
// incremented Generation per D167).
type GeneratedViewInstance struct {
	ClientID        string                 `json:"client_id"`
	ViewInstanceID  string                 `json:"view_instance_id"`
	Generation      uint64                 `json:"generation"`
	DefinitionID    string                 `json:"definition_id"`
	SourceKey       GeneratedViewSourceKey `json:"source_key"`
	PresentationRev int64                  `json:"presentation_rev"`
	SnapshotID      string                 `json:"snapshot_id"`
	Dirty           bool                   `json:"dirty,omitempty"`
	CreatedAt       time.Time              `json:"created_at"`
}

// ResolvedGeneratedView is the read payload returned by independent historical
// and active-pointer read APIs. OfflineReadable indicates the stored view and
// snapshot can be rendered locally without re-executing queries or contacting a model.
type ResolvedGeneratedView struct {
	Mode            GeneratedViewReadMode           `json:"mode"`
	DefinitionID    string                          `json:"definition_id"`
	SourceKey       GeneratedViewSourceKey          `json:"source_key"`
	Presentation    GeneratedViewDefinitionRevision `json:"presentation"`
	Snapshot        GeneratedViewResultSnapshot     `json:"snapshot"`
	PointerVersion  int64                           `json:"pointer_version,omitempty"`
	OfflineReadable bool                            `json:"offline_readable"`
}
