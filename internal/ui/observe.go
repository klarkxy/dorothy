package ui

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"sync"
	"time"
)

// Sentinel errors for P2-18 on-demand WebView observation (webview.md §4,
// V2-22, V2-23, V2-26, V2-27, V2-28, V2-29, V2-30, V2-31).
var (
	ErrObserveNoSelection      = errors.New("webview observe: no active selection or caret")
	ErrObserveUnsupported      = errors.New("webview observe: platform or page does not support reliable observation")
	ErrObserveAccessDenied     = errors.New("webview observe: access denied for view or restricted subpage")
	ErrObserveRefExpired       = errors.New("webview observe: reference expired or view changed")
	ErrObserveNodeReplaced     = errors.New("webview observe: target node replaced or content changed")
	ErrObserveTimeout          = errors.New("webview observe: observation query timed out")
	ErrObserveViewHidden       = errors.New("webview observe: background or hidden view cannot be observed")
	ErrObserveSensitiveBlocked = errors.New("webview observe: sensitive field cannot be exported")
	ErrObserveNoVision         = errors.New("webview observe: current agent lacks vision capability")
	ErrObserveUnmaskable       = errors.New("webview observe: sensitive region cannot be reliably masked for screenshot")
)

// ObserveErrorCode provides a stable machine-readable reason distinguishing
// "no selection", "unsupported", "access denied", "ref expired", "timeout",
// "sensitive blocked", "no vision", and "unmaskable" (webview.md §4).
type ObserveErrorCode string

const (
	ObserveErrNoSelection      ObserveErrorCode = "no_selection"
	ObserveErrUnsupported      ObserveErrorCode = "unsupported"
	ObserveErrAccessDenied     ObserveErrorCode = "access_denied"
	ObserveErrRefExpired       ObserveErrorCode = "ref_expired"
	ObserveErrNodeReplaced     ObserveErrorCode = "node_replaced"
	ObserveErrTimeout          ObserveErrorCode = "timeout"
	ObserveErrViewHidden       ObserveErrorCode = "view_hidden"
	ObserveErrSensitiveBlocked ObserveErrorCode = "sensitive_blocked"
	ObserveErrNoVision         ObserveErrorCode = "no_vision"
	ObserveErrUnmaskable       ObserveErrorCode = "unmaskable"
	ObserveErrUnavailable      ObserveErrorCode = "backend_unavailable"
)

// ObserveError wraps a sentinel observation error with a machine-readable code
// and a user-facing fallback guidance string (e.g. re-locate, manual quote,
// or text-only fallback per V2-26, V2-28, V2-31).
type ObserveError struct {
	Code         ObserveErrorCode
	Err          error
	Message      string
	FallbackHint string
}

func (e *ObserveError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	}
	return string(e.Code)
}

func (e *ObserveError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newObserveError(code ObserveErrorCode, sentinel error, msg, fallback string) *ObserveError {
	return &ObserveError{
		Code:         code,
		Err:          sentinel,
		Message:      msg,
		FallbackHint: fallback,
	}
}

// Defaults and hard safety bounds for on-demand observation.
const (
	DefaultObserveTimeout         = 3 * time.Second
	DefaultFocusContextRunes      = 120
	DefaultFocusSelectionMaxRunes = 1200
	DefaultSnapshotMaxDepth       = 6
	DefaultSnapshotMaxNodes       = 120
	DefaultSnapshotMaxNodeRunes   = 200
	DefaultSnapshotMaxBytes       = 16 * 1024
	DefaultScreenshotMaxW         = 1280
	DefaultScreenshotMaxH         = 960
	DefaultScreenshotPaddingCSS   = 8.0
	DefaultScreenshotTTL          = 2 * time.Minute
)

// ControlKind identifies the HTML/UI control holding local focus or selection.
type ControlKind string

const (
	ControlPlainText          ControlKind = "plain_text"
	ControlInput              ControlKind = "input"
	ControlTextarea           ControlKind = "textarea"
	ControlContentEditable    ControlKind = "contenteditable"
	ControlCard               ControlKind = "card"
	ControlCanvas             ControlKind = "canvas"
	ControlPassword           ControlKind = "password"
	ControlRestrictedSubframe ControlKind = "restricted_subframe"
	ControlOther              ControlKind = "other"
)

// SelectionKind distinguishes collapsed caret vs highlighted range vs object ref (V2-27).
type SelectionKind string

const (
	SelectionNone   SelectionKind = "none"
	SelectionCaret  SelectionKind = "caret"
	SelectionRange  SelectionKind = "range"
	SelectionObject SelectionKind = "object"
)

// BlurTarget classifies why a WebView lost focus (webview.md §2.2).
type BlurTarget string

const (
	BlurToHostComposer       BlurTarget = "host_composer"
	BlurToOtherApp           BlurTarget = "other_app"
	BlurUserClearedSelection BlurTarget = "user_cleared_selection"
	BlurUnknown              BlurTarget = "unknown"
)

// MessageTriggerSource separates master-initiated chat turns from background
// events, reminders, and idle wakeups (V2-22, V2-26).
type MessageTriggerSource string

const (
	TriggerMasterMessage   MessageTriggerSource = "master_message"
	TriggerBackgroundEvent MessageTriggerSource = "background_event"
	TriggerReminder        MessageTriggerSource = "reminder"
	TriggerIdle            MessageTriggerSource = "idle"
)

// ObservationMode enumerates read-only observation capabilities supported by a view.
type ObservationMode string

const (
	ObserveModeRef        ObservationMode = "ref"
	ObserveModeFocus      ObservationMode = "focus"
	ObserveModeSnapshot   ObservationMode = "snapshot"
	ObserveModeScreenshot ObservationMode = "screenshot"
)

// ObservationNeed classifies the minimal level of page observation needed for a
// query, enforcing progressive order: ref -> selection -> snapshot -> local screenshot -> viewport screenshot.
type ObservationNeed string

const (
	NeedNone               ObservationNeed = "none"
	NeedRefOnly            ObservationNeed = "ref_only"
	NeedSelectionText      ObservationNeed = "selection_text"
	NeedNearbyStructure    ObservationNeed = "nearby_structure"
	NeedLocalVisual        ObservationNeed = "local_visual"
	NeedViewportLayout     ObservationNeed = "viewport_layout"
	NeedUnreadableFallback ObservationNeed = "manual_fallback"
)

// AgentCapabilities describes the current Agent's input capabilities so visual
// capture is skipped cleanly when the Agent lacks vision support (V2-31).
type AgentCapabilities struct {
	SupportsVision bool
	ModelName      string
}

// ObservationPlan recommends the minimum ordered observation steps for a need.
type ObservationPlan struct {
	Steps               []ObservationMode
	UseLocalScreenshot  bool
	UseViewportCapture  bool
	NeedsAppContext     bool
	ScreenshotZero      bool
	FallbackExplanation string
}

// SelectMinimalObservationPlan chooses the minimum read-only observation path
// for a given need without invoking business App Context or unnecessary captures
// (webview.md §1, §3, V2-23, V2-30, V2-31).
func SelectMinimalObservationPlan(need ObservationNeed, agent AgentCapabilities) ObservationPlan {
	switch need {
	case NeedNone:
		return ObservationPlan{ScreenshotZero: true}
	case NeedRefOnly:
		return ObservationPlan{
			Steps:          []ObservationMode{ObserveModeRef},
			ScreenshotZero: true,
		}
	case NeedSelectionText:
		return ObservationPlan{
			Steps:          []ObservationMode{ObserveModeRef, ObserveModeFocus},
			ScreenshotZero: true,
		}
	case NeedNearbyStructure:
		return ObservationPlan{
			Steps:          []ObservationMode{ObserveModeRef, ObserveModeFocus, ObserveModeSnapshot},
			ScreenshotZero: true,
		}
	case NeedLocalVisual:
		if !agent.SupportsVision {
			return ObservationPlan{
				Steps:               []ObservationMode{ObserveModeRef, ObserveModeSnapshot},
				ScreenshotZero:      true,
				FallbackExplanation: "当前 Agent 不支持视觉输入，已跳过截图并回退到结构摘要或文字描述路径。",
			}
		}
		return ObservationPlan{
			Steps:              []ObservationMode{ObserveModeRef, ObserveModeScreenshot},
			UseLocalScreenshot: true,
		}
	case NeedViewportLayout:
		if !agent.SupportsVision {
			return ObservationPlan{
				Steps:               []ObservationMode{ObserveModeSnapshot},
				ScreenshotZero:      true,
				FallbackExplanation: "当前 Agent 不支持视觉输入，已跳过整屏截图并改用精简结构路径。",
			}
		}
		return ObservationPlan{
			Steps:              []ObservationMode{ObserveModeSnapshot, ObserveModeScreenshot},
			UseViewportCapture: true,
		}
	default:
		return ObservationPlan{
			ScreenshotZero:      true,
			FallbackExplanation: "无法自动观察当前目标，请使用文字说明或手动引用。",
		}
	}
}

// LocalFocusInput represents lightweight focus/caret/selection metadata recorded
// strictly inside the container while the master interacts with a WebView.
// It deliberately carries NO document body, keystroke history, or screenshot (V2-22).
type LocalFocusInput struct {
	ControlKind        ControlKind
	Role               string
	Label              string
	FieldName          string
	InputType          string
	Autocomplete       string
	ObjectID           string
	NodeID             string
	NodeFingerprint    string
	DocumentRevision   string
	SelectionKind      SelectionKind
	StartOffset        int
	EndOffset          int
	RangeLabel         string
	Sensitive          bool
	RestrictedSubframe bool
	UnreliablePreserve bool // true when platform cannot reliably distinguish blur vs clear
	ExplicitClear      bool // true when the master explicitly cleared selection inside the page
}

// LocalFocusRef is the container-local reference retained across WebView blur
// when the master clicks the chat composer (webview.md §2, V2-27, V2-28).
type LocalFocusRef struct {
	RefID              string
	Seq                uint64
	ViewID             string
	AppID              string
	NavEpoch           uint64
	Origin             string
	Trust              AppTrustLevel
	SourceLabel        string
	ControlKind        ControlKind
	Role               string
	Label              string
	ObjectID           string
	NodeID             string
	NodeFingerprint    string
	DocumentRevision   string
	SelectionKind      SelectionKind
	StartOffset        int
	EndOffset          int
	RangeLabel         string
	Sensitive          bool
	RestrictedSubframe bool
	ReliablePreserve   bool
	PreservedOnBlur    bool
	NeedsExplicitQuote bool
	CapturedAt         time.Time
	BlurPreservedAt    time.Time
}

// MessageBindOptions controls optional binding of a chat message to the active
// WebView at send time (webview.md §2.3, V2-22, V2-26).
type MessageBindOptions struct {
	RequestID        string
	MessageText      string
	Source           MessageTriggerSource
	ExplicitQuote    *ViewSelectionRef
	BindToActiveView bool
	AutoDetectDeixis bool
}

// PinnedObservationTarget freezes the exact view instance, navigation epoch,
// origin, and target node at send time so subsequent tab switches, reloads,
// cancellations, or node replacements never silently drift the request (V2-26, V2-28).
type PinnedObservationTarget struct {
	RequestID        string
	ViewID           string
	AppID            string
	NavEpoch         uint64
	Origin           string
	Trust            AppTrustLevel
	SourceLabel      string
	ObjectID         string
	ControlKind      ControlKind
	NodeID           string
	NodeFingerprint  string
	DocumentRevision string
	SelectionKind    SelectionKind
	StartOffset      int
	EndOffset        int
	RangeLabel       string
	LocalRefSeq      uint64
	Explicit         bool
	QuotedText       string
	HintLabel        string
	PinnedAt         time.Time
}

// AppListEntry is the minimal read-only metadata returned by ObserveAppList
// (`dorothy app list`): active status, trust, canonical origin, and observation
// modes — strictly zero page body, zero full URL path/query, zero accounts (webview.md §1).
type AppListEntry struct {
	ViewID           string            `json:"view_id"`
	AppID            string            `json:"app_id"`
	Title            string            `json:"title"`
	Trust            AppTrustLevel     `json:"trust"`
	Origin           string            `json:"origin"`
	Status           ViewStatus        `json:"status"`
	Active           bool              `json:"active"`
	Visible          bool              `json:"visible"`
	HasLocalFocusRef bool              `json:"has_local_focus_ref"`
	HasSelectionHint string            `json:"has_selection_hint,omitempty"`
	ObservationModes []ObservationMode `json:"observation_modes"`
	DegradedReason   string            `json:"degraded_reason,omitempty"`
}

// AppListResult is the output of ObserveAppList (`dorothy app list`).
type AppListResult struct {
	ActiveAppID string         `json:"active_app_id,omitempty"`
	Apps        []AppListEntry `json:"apps"`
	ObservedAt  time.Time      `json:"observed_at"`
}

// FocusObserveRequest requests on-demand focus/caret/selection reading (`dorothy app focus`).
type FocusObserveRequest struct {
	RequestID         string
	Pinned            *PinnedObservationTarget
	AppID             string // optional when Pinned is nil; defaults to active app
	ExpectedViewID    string
	ExpectedNavEpoch  uint64
	ExpectedOrigin    string
	IncludeContext    bool
	MaxSelectionRunes int
	MaxContextRunes   int
	RequireVisible    bool
}

// FocusObserveResult is the sanitized, provenance-tagged output of ObserveFocus.
type FocusObserveResult struct {
	ViewID               string        `json:"view_id"`
	AppID                string        `json:"app_id"`
	NavEpoch             uint64        `json:"nav_epoch"`
	Origin               string        `json:"origin"`
	Trust                AppTrustLevel `json:"trust"`
	SourceLabel          string        `json:"source_label"`
	ObjectID             string        `json:"object_id,omitempty"`
	NodeID               string        `json:"node_id,omitempty"`
	NodeFingerprint      string        `json:"node_fingerprint,omitempty"`
	ControlKind          ControlKind   `json:"control_kind"`
	Role                 string        `json:"role"`
	Label                string        `json:"label,omitempty"`
	SelectionKind        SelectionKind `json:"selection_kind"`
	StartOffset          int           `json:"start_offset"`
	EndOffset            int           `json:"end_offset"`
	RangeLabel           string        `json:"range_label,omitempty"`
	SelectedText         string        `json:"selected_text,omitempty"`
	BeforeContext        string        `json:"before_context,omitempty"`
	AfterContext         string        `json:"after_context,omitempty"`
	Truncated            bool          `json:"truncated"`
	OmittedRunes         int           `json:"omitted_runes,omitempty"`
	RedactedSecrets      bool          `json:"redacted_secrets,omitempty"`
	UntrustedExternal    bool          `json:"untrusted_external"`
	NotMasterInstruction bool          `json:"not_master_instruction"`
	NotWriteConfirmation bool          `json:"not_write_confirmation"`
	ObservedAt           time.Time     `json:"observed_at"`
}

// FormatFencedForModel wraps the focus excerpt in D41 untrusted-observation fences.
func (r FocusObserveResult) FormatFencedForModel() string {
	var b strings.Builder
	fmt.Fprintf(&b, "control=%s role=%s selection=%s offsets=%d..%d",
		r.ControlKind, r.Role, r.SelectionKind, r.StartOffset, r.EndOffset)
	if r.ObjectID != "" {
		fmt.Fprintf(&b, " object=%s", r.ObjectID)
	}
	if r.Label != "" {
		fmt.Fprintf(&b, " label=%q", r.Label)
	}
	if r.RangeLabel != "" {
		fmt.Fprintf(&b, " range=%q", r.RangeLabel)
	}
	if r.Truncated {
		fmt.Fprintf(&b, " truncated=true omitted_runes=%d", r.OmittedRunes)
	}
	b.WriteByte('\n')
	if r.BeforeContext != "" {
		fmt.Fprintf(&b, "before: %s\n", r.BeforeContext)
	}
	if r.SelectedText != "" {
		fmt.Fprintf(&b, "selected: %s\n", r.SelectedText)
	}
	if r.AfterContext != "" {
		fmt.Fprintf(&b, "after: %s\n", r.AfterContext)
	}
	return FenceUntrustedObservation(r.ViewID, r.NavEpoch, r.Origin, r.Trust, "focus", b.String())
}

// SnapshotScope chooses whether ObserveSnapshot focuses around the target or covers the viewport.
type SnapshotScope string

const (
	SnapshotScopeAroundTarget SnapshotScope = "around_target"
	SnapshotScopeViewport     SnapshotScope = "viewport"
)

// SnapshotLimits bounds visible DOM/accessibility tree output.
type SnapshotLimits struct {
	MaxDepth         int
	MaxNodes         int
	MaxTextPerNode   int
	MaxTotalBytes    int
	IncludePositions bool
}

func (l SnapshotLimits) withDefaults() SnapshotLimits {
	if l.MaxDepth <= 0 {
		l.MaxDepth = DefaultSnapshotMaxDepth
	}
	if l.MaxNodes <= 0 {
		l.MaxNodes = DefaultSnapshotMaxNodes
	}
	if l.MaxTextPerNode <= 0 {
		l.MaxTextPerNode = DefaultSnapshotMaxNodeRunes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultSnapshotMaxBytes
	}
	return l
}

// SnapshotObserveRequest requests a bounded visible DOM/a11y tree summary (`dorothy app snapshot`).
type SnapshotObserveRequest struct {
	RequestID        string
	Pinned           *PinnedObservationTarget
	AppID            string
	ExpectedViewID   string
	ExpectedNavEpoch uint64
	ExpectedOrigin   string
	Scope            SnapshotScope
	TargetNodeID     string
	Limits           SnapshotLimits
	RequireVisible   bool
}

// VirtualListClip records virtualized list bounds so callers know unrendered
// items cannot be inferred from the visible viewport (webview.md §1, V2-29).
type VirtualListClip struct {
	ContainerID   string `json:"container_id,omitempty"`
	Label         string `json:"label,omitempty"`
	TotalItems    int    `json:"total_items"`
	VisibleStart  int    `json:"visible_start"`
	VisibleEnd    int    `json:"visible_end"`
	OmittedBefore int    `json:"omitted_before"`
	OmittedAfter  int    `json:"omitted_after"`
	RangeSummary  string `json:"range_summary"`
}

// SnapshotNode is one sanitized visible semantic node in ObserveSnapshot output.
type SnapshotNode struct {
	NodeID             string           `json:"node_id,omitempty"`
	Role               string           `json:"role"`
	Tag                string           `json:"tag,omitempty"`
	Label              string           `json:"label,omitempty"`
	Text               string           `json:"text,omitempty"`
	Selected           bool             `json:"selected,omitempty"`
	Focused            bool             `json:"focused,omitempty"`
	Disabled           bool             `json:"disabled,omitempty"`
	ColumnLabel        string           `json:"column_label,omitempty"`
	CardID             string           `json:"card_id,omitempty"`
	CardTitle          string           `json:"card_title,omitempty"`
	NodePath           string           `json:"node_path,omitempty"`
	AmbiguousLabel     bool             `json:"ambiguous_label,omitempty"`
	DisambiguationHint string           `json:"disambiguation_hint,omitempty"`
	WritableByCoords   bool             `json:"writable_by_coords"`
	SensitiveRedacted  bool             `json:"sensitive_redacted,omitempty"`
	Restricted         bool             `json:"restricted,omitempty"`
	VirtualList        *VirtualListClip `json:"virtual_list,omitempty"`
	Children           []SnapshotNode   `json:"children,omitempty"`
}

// SnapshotClipInfo explicitly reports every truncation / clipping boundary (V2-29).
type SnapshotClipInfo struct {
	NodeCount       int               `json:"node_count"`
	MaxDepthReached int               `json:"max_depth_reached"`
	Truncated       bool              `json:"truncated"`
	DepthClipped    bool              `json:"depth_clipped,omitempty"`
	NodeClipped     bool              `json:"node_clipped,omitempty"`
	ByteClipped     bool              `json:"byte_clipped,omitempty"`
	OmittedNodes    int               `json:"omitted_nodes,omitempty"`
	TotalBytes      int               `json:"total_bytes"`
	VirtualLists    []VirtualListClip `json:"virtual_lists,omitempty"`
}

// SnapshotObserveResult is the bounded, sanitized output of ObserveSnapshot.
type SnapshotObserveResult struct {
	ViewID                   string           `json:"view_id"`
	AppID                    string           `json:"app_id"`
	NavEpoch                 uint64           `json:"nav_epoch"`
	Origin                   string           `json:"origin"`
	Trust                    AppTrustLevel    `json:"trust"`
	Scope                    SnapshotScope    `json:"scope"`
	Nodes                    []SnapshotNode   `json:"nodes"`
	Clip                     SnapshotClipInfo `json:"clip"`
	AmbiguousLabels          map[string]int   `json:"ambiguous_labels,omitempty"`
	CoordinateWriteForbidden bool             `json:"coordinate_write_forbidden"`
	RedactedSensitiveCount   int              `json:"redacted_sensitive_count,omitempty"`
	RestrictedSubframeCount  int              `json:"restricted_subframe_count,omitempty"`
	UntrustedExternal        bool             `json:"untrusted_external"`
	NotMasterInstruction     bool             `json:"not_master_instruction"`
	NotWriteConfirmation     bool             `json:"not_write_confirmation"`
	ObservedAt               time.Time        `json:"observed_at"`
}

// FormatFencedForModel renders the bounded snapshot as a D41-fenced text block.
func (r SnapshotObserveResult) FormatFencedForModel() string {
	var b strings.Builder
	fmt.Fprintf(&b, "scope=%s nodes=%d truncated=%v coordinate_write_forbidden=%v\n",
		r.Scope, r.Clip.NodeCount, r.Clip.Truncated, r.CoordinateWriteForbidden)
	for _, vl := range r.Clip.VirtualLists {
		fmt.Fprintf(&b, "virtual_list[%s]: %s (omitted_before=%d omitted_after=%d)\n",
			vl.Label, vl.RangeSummary, vl.OmittedBefore, vl.OmittedAfter)
	}
	if len(r.AmbiguousLabels) > 0 {
		keys := make([]string, 0, len(r.AmbiguousLabels))
		for k := range r.AmbiguousLabels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "ambiguous_action=%q count=%d (must disambiguate by card/object ID; coordinate writes forbidden)\n",
				k, r.AmbiguousLabels[k])
		}
	}
	var writeNodes func(nodes []SnapshotNode, indent int)
	writeNodes = func(nodes []SnapshotNode, indent int) {
		pad := strings.Repeat("  ", indent)
		for _, n := range nodes {
			fmt.Fprintf(&b, "%s- [%s]", pad, n.Role)
			if n.ColumnLabel != "" {
				fmt.Fprintf(&b, " col=%q", n.ColumnLabel)
			}
			if n.CardID != "" {
				fmt.Fprintf(&b, " card=%s", n.CardID)
			}
			if n.Label != "" {
				fmt.Fprintf(&b, " label=%q", n.Label)
			}
			if n.Selected {
				b.WriteString(" selected=true")
			}
			if n.Focused {
				b.WriteString(" focused=true")
			}
			if n.SensitiveRedacted {
				b.WriteString(" [REDACTED_SENSITIVE]")
			} else if n.Restricted {
				b.WriteString(" [RESTRICTED_SUBPAGE]")
			} else if n.Text != "" {
				fmt.Fprintf(&b, " text=%q", n.Text)
			}
			if n.AmbiguousLabel {
				b.WriteString(" ambiguous=true")
			}
			b.WriteByte('\n')
			if len(n.Children) > 0 {
				writeNodes(n.Children, indent+1)
			}
		}
	}
	writeNodes(r.Nodes, 0)
	return FenceUntrustedObservation(r.ViewID, r.NavEpoch, r.Origin, r.Trust, "snapshot", b.String())
}

// ScreenshotScope selects local cropped element/region vs visible WebView viewport.
type ScreenshotScope string

const (
	ScreenshotScopeElement  ScreenshotScope = "element"
	ScreenshotScopeViewport ScreenshotScope = "viewport"
)

// RectF describes a CSS-pixel rectangle relative to the WebView visible viewport.
type RectF struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

func (r RectF) Empty() bool {
	return r.W <= 0 || r.H <= 0
}

func (r RectF) Intersects(o RectF) bool {
	if r.Empty() || o.Empty() {
		return false
	}
	return r.X < o.X+o.W && o.X < r.X+r.W && r.Y < o.Y+o.H && o.Y < r.Y+r.H
}

// SensitiveRegion describes an on-screen sensitive or restricted rectangle
// reported by the view geometry probe for masking or fail-closed refusal (V2-31).
type SensitiveRegion struct {
	Kind            string `json:"kind"` // password, token, restricted_subframe, protected_media
	Label           string `json:"label,omitempty"`
	LogicalRect     RectF  `json:"logical_rect"`
	CanReliablyMask bool   `json:"can_reliably_mask"`
}

// ScreenshotObserveRequest requests an on-demand local or viewport capture (`dorothy app screenshot`).
type ScreenshotObserveRequest struct {
	RequestID               string
	Pinned                  *PinnedObservationTarget
	AppID                   string
	ExpectedViewID          string
	ExpectedNavEpoch        uint64
	ExpectedOrigin          string
	Agent                   AgentCapabilities
	Scope                   ScreenshotScope
	TargetNodeID            string
	ExplicitLogicalRect     *RectF // optional explicit CSS rect within the WebView viewport
	PaddingCSS              float64
	MaxOutputWidth          int
	MaxOutputHeight         int
	AllowReuseWithinRequest bool
}

// ScreenshotRef is the short-lived image handle returned by ObserveScreenshot.
// Raw PNG bytes are kept ephemeral in memory (never stuffed as base64 into text
// or persisted into history/logs, per webview.md §1 & §4).
type ScreenshotRef struct {
	RefID     string          `json:"ref_id"`
	RequestID string          `json:"request_id,omitempty"`
	ViewID    string          `json:"view_id"`
	AppID     string          `json:"app_id"`
	NavEpoch  uint64          `json:"nav_epoch"`
	Origin    string          `json:"origin"`
	Trust     AppTrustLevel   `json:"trust"`
	Scope     ScreenshotScope `json:"scope"`
	MIMEType  string          `json:"mime_type"`
	Width     int             `json:"width"`
	Height    int             `json:"height"`
	ByteSize  int             `json:"byte_size"`
	SHA256    string          `json:"sha256"`
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt time.Time       `json:"expires_at"`
}

// ScreenshotMetrics records capture telemetry for V2-30 & Issue #20 step 3.
type ScreenshotMetrics struct {
	CaptureCount         int             `json:"capture_count"`
	CacheHit             bool            `json:"cache_hit"`
	Scope                ScreenshotScope `json:"scope"`
	LogicalRect          RectF           `json:"logical_rect"`
	PhysicalRect         image.Rectangle `json:"physical_rect"`
	ViewportLogicalW     float64         `json:"viewport_logical_w"`
	ViewportLogicalH     float64         `json:"viewport_logical_h"`
	SourceWidth          int             `json:"source_width"`
	SourceHeight         int             `json:"source_height"`
	OutputWidth          int             `json:"output_width"`
	OutputHeight         int             `json:"output_height"`
	ZoomFactor           float64         `json:"zoom_factor"`
	DevicePixelRatio     float64         `json:"device_pixel_ratio"`
	ByteSize             int             `json:"byte_size"`
	Duration             time.Duration   `json:"duration"`
	EstimatedImageTokens int             `json:"estimated_image_tokens"`
	MaskedRegions        int             `json:"masked_regions"`
	MaskedKinds          []string        `json:"masked_kinds,omitempty"`
}

// ScreenshotObserveResult is returned by ObserveScreenshot.
type ScreenshotObserveResult struct {
	Ref                  ScreenshotRef     `json:"ref"`
	Metrics              ScreenshotMetrics `json:"metrics"`
	UntrustedExternal    bool              `json:"untrusted_external"`
	NotMasterInstruction bool              `json:"not_master_instruction"`
	NotWriteConfirmation bool              `json:"not_write_confirmation"`
}

// ObserveMetrics exposes deterministic observation counters for verification
// (V2-22, V2-23, V2-26, V2-27, V2-30).
type ObserveMetrics struct {
	LocalFocusUpdates         int
	ContextRequests           int
	EditEventReports          int
	AppListCalls              int
	FocusCalls                int
	SnapshotCalls             int
	ScreenshotCalls           int
	ScreenshotCacheHits       int
	AppContextCalls           int
	AgentTurnsTriggered       int
	BlockedSensitiveCount     int
	ExpiredRefCount           int
	TimeoutCount              int
	HiddenViewBlockedCount    int
	NoVisionBlockedCount      int
	UnmaskableBlockedCount    int
	TotalScreenshotBytes      int64
	TotalScreenshotDuration   time.Duration
	TotalEstimatedImageTokens int
	LiveEphemeralScreenshots  int
}

// --- Probe wire protocol between Go Observer and WebView Eval (native JS or Fake fixture) ---

const (
	observeProbeFocusPrefix    = "/*dorothy:observe:focus*/"
	observeProbeSnapshotPrefix = "/*dorothy:observe:snapshot*/"
	observeProbeLayoutPrefix   = "/*dorothy:observe:layout*/"
)

// FocusProbePayload is the raw JSON structure returned by the read-only focus probe.
type FocusProbePayload struct {
	Origin             string        `json:"origin"`
	ControlKind        ControlKind   `json:"control_kind"`
	Role               string        `json:"role"`
	Label              string        `json:"label"`
	FieldName          string        `json:"field_name"`
	InputType          string        `json:"input_type"`
	Autocomplete       string        `json:"autocomplete"`
	ObjectID           string        `json:"object_id"`
	NodeID             string        `json:"node_id"`
	NodeFingerprint    string        `json:"node_fingerprint"`
	DocumentRevision   string        `json:"document_revision"`
	SelectionKind      SelectionKind `json:"selection_kind"`
	StartOffset        int           `json:"start_offset"`
	EndOffset          int           `json:"end_offset"`
	RangeLabel         string        `json:"range_label"`
	SelectedText       string        `json:"selected_text"`
	BeforeContext      string        `json:"before_context"`
	AfterContext       string        `json:"after_context"`
	Sensitive          bool          `json:"sensitive"`
	RestrictedSubframe bool          `json:"restricted_subframe"`
	Unsupported        bool          `json:"unsupported"`
	NodeMissing        bool          `json:"node_missing"`
}

// RawSnapshotNode is the unvalidated node structure returned by the read-only DOM probe.
type RawSnapshotNode struct {
	NodeID             string            `json:"node_id"`
	Role               string            `json:"role"`
	Tag                string            `json:"tag"`
	Label              string            `json:"label"`
	Text               string            `json:"text"`
	InputType          string            `json:"input_type"`
	FieldName          string            `json:"field_name"`
	Autocomplete       string            `json:"autocomplete"`
	Hidden             bool              `json:"hidden"`
	Selected           bool              `json:"selected"`
	Focused            bool              `json:"focused"`
	Disabled           bool              `json:"disabled"`
	Sensitive          bool              `json:"sensitive"`
	RestrictedSubframe bool              `json:"restricted_subframe"`
	ColumnLabel        string            `json:"column_label"`
	CardID             string            `json:"card_id"`
	CardTitle          string            `json:"card_title"`
	VirtualList        *VirtualListClip  `json:"virtual_list,omitempty"`
	Children           []RawSnapshotNode `json:"children,omitempty"`
}

// SnapshotProbePayload is the raw JSON structure returned by the read-only snapshot probe.
type SnapshotProbePayload struct {
	Origin      string            `json:"origin"`
	TargetFound bool              `json:"target_found"`
	Nodes       []RawSnapshotNode `json:"nodes"`
}

// LayoutProbePayload describes visible viewport, target element bounds, and
// sensitive/restricted regions for on-demand screenshot cropping & masking.
type LayoutProbePayload struct {
	Origin            string            `json:"origin"`
	ViewportLogicalW  float64           `json:"viewport_logical_w"`
	ViewportLogicalH  float64           `json:"viewport_logical_h"`
	ScrollX           float64           `json:"scroll_x"`
	ScrollY           float64           `json:"scroll_y"`
	ZoomFactor        float64           `json:"zoom_factor"`
	DevicePixelRatio  float64           `json:"device_pixel_ratio"`
	FrameRevision     string            `json:"frame_revision"`
	DynamicContent    bool              `json:"dynamic_content"`
	TargetFound       bool              `json:"target_found"`
	TargetLogicalRect RectF             `json:"target_logical_rect"`
	TargetSensitive   bool              `json:"target_sensitive"`
	TargetRestricted  bool              `json:"target_restricted"`
	ProtectedMedia    bool              `json:"protected_media"`
	Unsupported       bool              `json:"unsupported"`
	SensitiveRegions  []SensitiveRegion `json:"sensitive_regions"`
}

// --- WebViewObserver implementation ---

type ephemeralScreenshot struct {
	ref      ScreenshotRef
	cacheKey string
	pngBytes []byte
	metrics  ScreenshotMetrics
}

// WebViewObserver implements P2-18 on-demand, zero-polling observation over
// SidebarManager's host-managed WebView containers.
//
// Lock invariant: SidebarManager.mu may invoke WebViewObserver's internal
// invalidation helpers (which acquire obs.mu), so WebViewObserver MUST NEVER
// acquire SidebarManager.mu while holding obs.mu.
type WebViewObserver struct {
	sidebar *SidebarManager

	mu                 sync.Mutex
	nextSeq            uint64
	timeout            time.Duration
	screenshotTTL      time.Duration
	nowFn              func() time.Time
	localFocus         map[string]*LocalFocusRef // keyed by ViewID
	cancelledSeq       map[string]uint64         // ViewID -> seq at which selection was cancelled
	dismissedSeq       map[string]uint64         // ViewID -> seq at which ref was explicitly dismissed
	cancelledAt        map[string]time.Time      // ViewID -> timestamp of last cancel/invalidate
	dismissedAt        map[string]time.Time      // ViewID -> timestamp of last explicit dismiss
	explicitQuotes     map[string]uint64         // selectionRefKey -> seq assigned on ExplicitQuoteSelection
	dismissedQuoteKeys map[string]bool           // selectionRefKey -> explicitly dismissed
	pinnedRequests     map[string]*PinnedObservationTarget
	releasedRequests   map[string]bool
	ephemeralImages    map[string]*ephemeralScreenshot // keyed by RefID
	requestCacheIndex  map[string]string               // requestID+"|"+cacheKey -> RefID
	metrics            ObserveMetrics
}

// Observer returns the SidebarManager's on-demand WebViewObserver, creating it
// lazily without spawning any background goroutines or polling timers.
func (m *SidebarManager) Observer() *WebViewObserver {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.observer == nil {
		m.observer = newWebViewObserver(m)
	}
	return m.observer
}

// Observer returns the on-demand P2-18 WebViewObserver attached to State's sidebar.
func (s *State) Observer() *WebViewObserver {
	return s.Sidebar().Observer()
}

func newWebViewObserver(sb *SidebarManager) *WebViewObserver {
	return &WebViewObserver{
		sidebar:            sb,
		timeout:            DefaultObserveTimeout,
		screenshotTTL:      DefaultScreenshotTTL,
		nowFn:              time.Now,
		localFocus:         make(map[string]*LocalFocusRef),
		cancelledSeq:       make(map[string]uint64),
		dismissedSeq:       make(map[string]uint64),
		cancelledAt:        make(map[string]time.Time),
		dismissedAt:        make(map[string]time.Time),
		explicitQuotes:     make(map[string]uint64),
		dismissedQuoteKeys: make(map[string]bool),
		pinnedRequests:     make(map[string]*PinnedObservationTarget),
		releasedRequests:   make(map[string]bool),
		ephemeralImages:    make(map[string]*ephemeralScreenshot),
		requestCacheIndex:  make(map[string]string),
	}
}

func selectionRefKey(r ViewSelectionRef) string {
	return fmt.Sprintf("%s|%d|%s|%s|%s|%s|%d",
		r.ViewID, r.NavEpoch, r.Origin, r.ObjectID, r.RangeLabel, r.TextPreview, r.CapturedAt.UnixNano())
}

// SetTimeout overrides the default per-query observation deadline (primarily for tests).
func (o *WebViewObserver) SetTimeout(d time.Duration) {
	if d <= 0 {
		d = DefaultObserveTimeout
	}
	o.mu.Lock()
	o.timeout = d
	o.mu.Unlock()
}

// SetScreenshotTTL overrides the ephemeral screenshot lifetime.
func (o *WebViewObserver) SetScreenshotTTL(d time.Duration) {
	if d <= 0 {
		d = DefaultScreenshotTTL
	}
	o.mu.Lock()
	o.screenshotTTL = d
	o.mu.Unlock()
}

// SetNowFunc overrides the observer's clock for deterministic expiry tests.
func (o *WebViewObserver) SetNowFunc(fn func() time.Time) {
	o.mu.Lock()
	if fn == nil {
		o.nowFn = time.Now
	} else {
		o.nowFn = fn
	}
	o.mu.Unlock()
}

func (o *WebViewObserver) nowLocked() time.Time {
	if o.nowFn != nil {
		return o.nowFn()
	}
	return time.Now()
}

// Metrics returns a point-in-time copy of all observation counters.
func (o *WebViewObserver) Metrics() ObserveMetrics {
	o.mu.Lock()
	defer o.mu.Unlock()
	m := o.metrics
	m.LiveEphemeralScreenshots = len(o.ephemeralImages)
	return m
}

// --- Internal lifecycle invalidation hooks (called from SidebarManager under sidebar.mu) ---

func (o *WebViewObserver) invalidateView(viewID, _ string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.nextSeq++
	delete(o.localFocus, viewID)
	o.cancelledSeq[viewID] = o.nextSeq
	o.cancelledAt[viewID] = o.nowLocked()
	o.purgeViewScreenshotsLocked(viewID)
}

func (o *WebViewObserver) invalidateSelection(viewID, _ string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.nextSeq++
	delete(o.localFocus, viewID)
	o.cancelledSeq[viewID] = o.nextSeq
	o.cancelledAt[viewID] = o.nowLocked()
}

func (o *WebViewObserver) dismissSelection(viewID string) {
	o.dismissSelectionRef(viewID, nil)
}

func (o *WebViewObserver) dismissSelectionRef(viewID string, ref *ViewSelectionRef) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.nextSeq++
	now := o.nowLocked()
	delete(o.localFocus, viewID)
	o.dismissedSeq[viewID] = o.nextSeq
	o.cancelledSeq[viewID] = o.nextSeq
	o.dismissedAt[viewID] = now
	o.cancelledAt[viewID] = now
	if ref != nil {
		o.dismissedQuoteKeys[selectionRefKey(*ref)] = true
	}
}

func (o *WebViewObserver) clearAllEphemeral() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.localFocus = make(map[string]*LocalFocusRef)
	o.explicitQuotes = make(map[string]uint64)
	o.dismissedQuoteKeys = make(map[string]bool)
	o.pinnedRequests = make(map[string]*PinnedObservationTarget)
	o.ephemeralImages = make(map[string]*ephemeralScreenshot)
	o.requestCacheIndex = make(map[string]string)
}

func (o *WebViewObserver) purgeViewScreenshotsLocked(viewID string) {
	for refID, item := range o.ephemeralImages {
		if item.ref.ViewID == viewID {
			delete(o.ephemeralImages, refID)
			if item.ref.RequestID != "" && item.cacheKey != "" {
				delete(o.requestCacheIndex, item.ref.RequestID+"|"+item.cacheKey)
			}
		}
	}
}

func (o *WebViewObserver) purgeExpiredScreenshotsLocked(now time.Time) {
	for refID, item := range o.ephemeralImages {
		if !now.Before(item.ref.ExpiresAt) {
			delete(o.ephemeralImages, refID)
			if item.ref.RequestID != "" && item.cacheKey != "" {
				delete(o.requestCacheIndex, item.ref.RequestID+"|"+item.cacheKey)
			}
		}
	}
}

// --- Local focus / blur / cancel / explicit-quote management (V2-22, V2-27, V2-28) ---

type viewRuntimeMeta struct {
	appID          string
	title          string
	trust          AppTrustLevel
	binding        ViewBinding
	status         ViewStatus
	degradedReason string
	currentURL     string
	active         bool
	visible        bool
	instance       WebViewInstance
}

func (o *WebViewObserver) snapshotViewByApp(appID string) (*viewRuntimeMeta, error) {
	sb := o.sidebar
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if appID == "" {
		appID = sb.activeAppID
	}
	if appID == "" {
		return nil, newObserveError(ObserveErrNoSelection, ErrViewNotFound, "no active side view", "请先打开并定位目标侧边 App。")
	}
	panel, ok := sb.panels[appID]
	if !ok {
		return nil, newObserveError(ObserveErrRefExpired, ErrViewNotFound, fmt.Sprintf("view for app %q is closed", appID), "视图已关闭，请重新打开并选择目标。")
	}
	return o.panelToMetaLocked(panel), nil
}

func (o *WebViewObserver) snapshotViewByID(viewID string) (*viewRuntimeMeta, *ViewBinding, bool) {
	sb := o.sidebar
	sb.mu.Lock()
	defer sb.mu.Unlock()
	var liveBinding *ViewBinding
	if b, ok := sb.bindings[viewID]; ok && b != nil {
		cp := b.Clone()
		liveBinding = &cp
	}
	panel := sb.findPanelByViewIDLocked(viewID)
	if panel == nil {
		return nil, liveBinding, false
	}
	return o.panelToMetaLocked(panel), liveBinding, true
}

func (o *WebViewObserver) panelToMetaLocked(panel *SideAppPanel) *viewRuntimeMeta {
	sb := o.sidebar
	active := panel.Descriptor.AppID == sb.activeAppID
	visible := active && (sb.wideLayoutMode || sb.narrowShowingSide) && panel.Status != ViewStatusClosed
	return &viewRuntimeMeta{
		appID:          panel.Descriptor.AppID,
		title:          panel.Descriptor.Title,
		trust:          panel.Descriptor.Trust,
		binding:        panel.Binding.Clone(),
		status:         panel.Status,
		degradedReason: panel.DegradedReason,
		currentURL:     panel.CurrentURL,
		active:         active,
		visible:        visible,
		instance:       panel.instance,
	}
}

// RecordLocalFocus stores lightweight local focus/caret/selection metadata for
// a view without making any context requests, edit event reports, screenshots,
// or Agent turns (V2-22, V2-27, webview.md §2.1).
func (o *WebViewObserver) RecordLocalFocus(appID string, in LocalFocusInput) (*LocalFocusRef, error) {
	meta, err := o.snapshotViewByApp(appID)
	if err != nil {
		return nil, err
	}
	if meta.status == ViewStatusDegraded {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview unavailable", "WebView 当前不可用，请使用文字说明或手动附加内容。")
	}
	if meta.binding.Revoked || meta.status == ViewStatusClosed {
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view binding is revoked", "请重新打开页面并定位选区。")
	}
	if meta.instance == nil || meta.instance.IsDestroyed() {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview unavailable", "WebView 当前不可用，请使用文字说明或手动附加内容。")
	}

	if in.ExplicitClear || in.SelectionKind == SelectionNone {
		o.sidebar.ClearPanelSelection(meta.appID)
		return nil, nil
	}

	sensitive := in.Sensitive || IsSensitiveField("", in.InputType, in.Autocomplete, in.FieldName, in.NodeID, in.Label, in.Role, false) || in.ControlKind == ControlPassword
	restricted := in.RestrictedSubframe || in.ControlKind == ControlRestrictedSubframe

	o.mu.Lock()
	o.nextSeq++
	seq := o.nextSeq
	now := o.nowLocked()
	o.metrics.LocalFocusUpdates++

	safeLabel := strings.TrimSpace(in.Label)
	safeRange := strings.TrimSpace(in.RangeLabel)
	if sensitive {
		safeLabel = "[敏感输入控件]"
		safeRange = ""
	} else if restricted {
		safeLabel = "[受限子页面]"
		safeRange = ""
	}

	ref := &LocalFocusRef{
		RefID:              fmt.Sprintf("fref-%s-%d", meta.binding.ViewID, seq),
		Seq:                seq,
		ViewID:             meta.binding.ViewID,
		AppID:              meta.appID,
		NavEpoch:           meta.binding.NavEpoch,
		Origin:             meta.binding.Origin,
		Trust:              meta.trust,
		SourceLabel:        meta.title,
		ControlKind:        in.ControlKind,
		Role:               strings.TrimSpace(in.Role),
		Label:              safeLabel,
		ObjectID:           strings.TrimSpace(in.ObjectID),
		NodeID:             strings.TrimSpace(in.NodeID),
		NodeFingerprint:    strings.TrimSpace(in.NodeFingerprint),
		DocumentRevision:   strings.TrimSpace(in.DocumentRevision),
		SelectionKind:      in.SelectionKind,
		StartOffset:        in.StartOffset,
		EndOffset:          in.EndOffset,
		RangeLabel:         safeRange,
		Sensitive:          sensitive,
		RestrictedSubframe: restricted,
		ReliablePreserve:   !in.UnreliablePreserve,
		CapturedAt:         now,
	}
	o.localFocus[meta.binding.ViewID] = ref
	cp := *ref
	o.mu.Unlock()

	// Update only a non-sensitive hint pill in SidebarManager — NEVER export
	// page body text or sensitive fields during local editing (V2-22, V2-31).
	// Guard strictly against (ViewID, NavEpoch, !Revoked) so a concurrent close,
	// reopen, or refresh can never have a stale view's pill stamped onto a new view.
	staleView := false
	o.sidebar.mu.Lock()
	p, ok := o.sidebar.panels[meta.appID]
	if !ok || p.Binding.ViewID != meta.binding.ViewID || p.Binding.NavEpoch != meta.binding.NavEpoch ||
		p.Binding.Revoked || p.Status == ViewStatusClosed || p.Status == ViewStatusDegraded {
		staleView = true
	} else if !sensitive && !restricted && ref.ReliablePreserve {
		hintRange := safeRange
		if hintRange == "" {
			switch ref.SelectionKind {
			case SelectionCaret:
				hintRange = "有光标"
			case SelectionRange:
				hintRange = "有选区"
			case SelectionObject:
				hintRange = "已选中对象"
			}
		}
		selRef := &ViewSelectionRef{
			ViewID:      p.Binding.ViewID,
			AppID:       p.Descriptor.AppID,
			NavEpoch:    p.Binding.NavEpoch,
			Origin:      p.Binding.Origin,
			ObjectID:    ref.ObjectID,
			TextPreview: "",
			RangeLabel:  strings.TrimSpace(hintRange),
			SourceLabel: p.Descriptor.Title,
			Trust:       p.Descriptor.Trust,
			CapturedAt:  o.sidebar.nowLocked(),
		}
		if selRef.ObjectID != "" {
			p.ActiveObjectID = selRef.ObjectID
		}
		p.Selection = selRef
		if o.sidebar.activeAppID == meta.appID {
			selCopy := *selRef
			o.sidebar.activeSelection = &selCopy
		}
	} else {
		// Ensure sensitive or unreliable refs never display a misleading selection pill.
		p.Selection = nil
		if o.sidebar.activeSelection != nil && o.sidebar.activeSelection.ViewID == meta.binding.ViewID {
			o.sidebar.activeSelection = nil
		}
	}
	o.sidebar.mu.Unlock()

	if staleView {
		o.mu.Lock()
		if cur, exists := o.localFocus[meta.binding.ViewID]; exists && cur.Seq == seq {
			delete(o.localFocus, meta.binding.ViewID)
		}
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view changed or closed while recording local focus", "页面已变化，请重新定位选区。")
	}

	return &cp, nil
}

// LocalFocusFor returns a copy of the retained local focus reference for appID
// if it is still valid against the live ViewBinding.
func (o *WebViewObserver) LocalFocusFor(appID string) (*LocalFocusRef, bool) {
	meta, err := o.snapshotViewByApp(appID)
	if err != nil || meta.binding.Revoked || meta.status != ViewStatusReady {
		return nil, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	ref, ok := o.localFocus[meta.binding.ViewID]
	if !ok || ref == nil {
		return nil, false
	}
	if ref.ViewID != meta.binding.ViewID || ref.NavEpoch != meta.binding.NavEpoch || ref.Origin != meta.binding.Origin {
		delete(o.localFocus, meta.binding.ViewID)
		return nil, false
	}
	if ref.Seq <= o.dismissedSeq[meta.binding.ViewID] || ref.Seq <= o.cancelledSeq[meta.binding.ViewID] {
		delete(o.localFocus, meta.binding.ViewID)
		return nil, false
	}
	cp := *ref
	return &cp, true
}

// HandleWebViewBlur handles focus moving out of a WebView (e.g. clicking the
// chat composer). Strictly ZERO screenshots, ZERO body reads, ZERO Agent wakes
// (webview.md §2.2, V2-27, V2-28).
func (o *WebViewObserver) HandleWebViewBlur(appID string, target BlurTarget) (*LocalFocusRef, bool) {
	meta, err := o.snapshotViewByApp(appID)
	if err != nil || meta.binding.Revoked {
		return nil, false
	}

	switch target {
	case BlurUserClearedSelection:
		o.sidebar.ClearPanelSelection(meta.appID)
		return nil, false

	case BlurToHostComposer:
		o.mu.Lock()
		defer o.mu.Unlock()
		ref, ok := o.localFocus[meta.binding.ViewID]
		if !ok || ref == nil {
			return nil, false
		}
		if ref.ViewID != meta.binding.ViewID || ref.NavEpoch != meta.binding.NavEpoch || ref.Origin != meta.binding.Origin {
			delete(o.localFocus, meta.binding.ViewID)
			return nil, false
		}
		if ref.Seq <= o.dismissedSeq[meta.binding.ViewID] || ref.Seq <= o.cancelledSeq[meta.binding.ViewID] {
			delete(o.localFocus, meta.binding.ViewID)
			return nil, false
		}
		if !ref.ReliablePreserve {
			ref.NeedsExplicitQuote = true
			cp := *ref
			return &cp, false
		}
		ref.PreservedOnBlur = true
		ref.BlurPreservedAt = o.nowLocked()
		cp := *ref
		return &cp, true

	default:
		// BlurToOtherApp or BlurUnknown: do not discard the panel's local ref
		// prematurely, but never take screenshots or promote it across views.
		return nil, false
	}
}

// CancelLocalSelection records that the master actively cleared selection inside
// the page, expiring both unpinned and in-flight selection references (V2-28).
func (o *WebViewObserver) CancelLocalSelection(appID string) {
	o.sidebar.ClearPanelSelection(appID)
}

// RemoveReference explicitly removes the active reference so stale local cache
// or delayed blur callbacks can never silently re-attach it (V2-28, webview.md §2.5).
func (o *WebViewObserver) RemoveReference(appID string) {
	meta, err := o.snapshotViewByApp(appID)
	o.sidebar.DismissActiveSelection()
	o.sidebar.ClearPendingDraftQuote()
	if err == nil && meta != nil {
		o.dismissSelection(meta.binding.ViewID)
	}
}

// ExplicitQuoteSelection creates a provenance-tagged explicit draft quote when
// automatic blur preservation is unavailable or when the master opts into manual
// attachment (V2-28, V2-31, webview.md §2). Never wakes Agent.
func (o *WebViewObserver) ExplicitQuoteSelection(appID, objectID, excerpt, rangeLabel string) (*ViewSelectionRef, error) {
	meta, err := o.snapshotViewByApp(appID)
	if err != nil {
		return nil, err
	}
	if meta.binding.Revoked || meta.status == ViewStatusClosed {
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view is closed or revoked", "请重新打开目标页面后再引用。")
	}
	// Check if local focus is currently on a sensitive or restricted control.
	if localRef, ok := o.LocalFocusFor(meta.appID); ok && (localRef.Sensitive || localRef.RestrictedSubframe) {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrSensitiveBlocked, ErrObserveSensitiveBlocked, "cannot quote content from a password/sensitive field or restricted subpage", "敏感字段或受限子页不可直接引用，请手工描述非敏感上下文。")
	}

	cleaned, _ := ScrubSensitiveTokens(strings.TrimSpace(excerpt))
	ref, err := o.sidebar.SetPanelSelection(meta.appID, objectID, cleaned, rangeLabel)
	if err != nil {
		return nil, err
	}
	if !o.sidebar.AttachActiveSelectionToDraft() {
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "failed to attach selection to draft", "选区已失效，请重新选择。")
	}
	o.mu.Lock()
	o.nextSeq++
	qKey := selectionRefKey(*ref)
	o.explicitQuotes[qKey] = o.nextSeq
	delete(o.dismissedQuoteKeys, qKey)
	o.mu.Unlock()
	return ref, nil
}

// --- Send-time pinning & chitchat / background isolation (V2-22, V2-23, V2-26, V2-28) ---

// NeedsActiveViewReference performs a conservative check for deictic phrases
// ("这里", "这段", "这个任务", "改一下这里", "this selection", etc.) that refer to
// the active side view. Ordinary chitchat returns false so zero page data is touched.
func NeedsActiveViewReference(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	if s == "" {
		return false
	}
	deicticMarkers := []string{
		"这里", "这儿", "这一段", "这段", "这句话", "这句", "这个任务", "这张卡", "这个卡片",
		"选区", "选中", "光标", "当前页面", "右边", "侧边", "配色", "布局", "画面", "截图",
		"this selection", "here", "this paragraph", "this task", "this card", "selected text",
	}
	for _, marker := range deicticMarkers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// PrepareMessageBinding optionally pins the active view's current reference at
// message send time WITHOUT reading page body text or capturing screenshots.
//
// Rules enforced:
//   - Non-master triggers (background completion, reminders, idle) NEVER bind or read the active view (V2-22, V2-26).
//   - Unrelated chitchat (no explicit quote, BindToActiveView=false, no deixis) returns (nil, nil) with zero reads (V2-22).
//   - Explicit quote takes highest priority (webview.md §2.3), and explicitly dismissed/cancelled quotes cannot be resurrected (V2-28).
//   - Unreliable blur preservation returns ErrObserveUnsupported with explicit-quote hint (V2-28).
//   - Sensitive / restricted focus refuses implicit binding (V2-31).
func (o *WebViewObserver) PrepareMessageBinding(opts MessageBindOptions) (*PinnedObservationTarget, error) {
	if opts.Source != "" && opts.Source != TriggerMasterMessage {
		// Background task completions, reminders, and idle events must never
		// touch or observe the active draft/view (V2-22, V2-26).
		return nil, nil
	}

	reqID := strings.TrimSpace(opts.RequestID)
	if reqID == "" {
		reqID = generateObserveID("req")
	}

	// Priority 1: explicit quote/attachment always wins.
	if opts.ExplicitQuote != nil {
		q := *opts.ExplicitQuote
		if err := o.sidebar.ResolveSelection(q); err != nil {
			o.mu.Lock()
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "explicit quote reference expired before send", "引用已失效，请重新选择或手动附加。")
		}
		meta, _, ok := o.snapshotViewByID(q.ViewID)
		if !ok || meta == nil {
			o.mu.Lock()
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "quoted view is no longer active", "原视图已关闭或变化，请重新定位。")
		}
		if meta.status == ViewStatusDegraded {
			return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "quoted view is degraded/unavailable", "WebView 当前不可用，请用文字或手动附加提供上下文。")
		}
		if meta.binding.Revoked || meta.status == ViewStatusClosed {
			o.mu.Lock()
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "quoted view is no longer active", "原视图已关闭或变化，请重新定位。")
		}

		// Reject explicitly dismissed or cancelled quotes so old cache cannot resurrect them (V2-28).
		qKey := selectionRefKey(q)
		o.mu.Lock()
		explicitlyDismissed := o.dismissedQuoteKeys[qKey]
		staleQuote := explicitlyDismissed
		if !staleQuote {
			if qSeq, known := o.explicitQuotes[qKey]; known {
				if qSeq <= o.dismissedSeq[q.ViewID] || qSeq <= o.cancelledSeq[q.ViewID] {
					staleQuote = true
				}
			} else {
				if dt, okD := o.dismissedAt[q.ViewID]; okD && !q.CapturedAt.After(dt) {
					staleQuote = true
				}
				if ct, okC := o.cancelledAt[q.ViewID]; okC && !q.CapturedAt.After(ct) {
					staleQuote = true
				}
			}
		}
		if staleQuote {
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "explicit quote was previously dismissed or cancelled", "已移除或取消的引用不可复用，请重新选择并引用。")
		}
		o.nextSeq++
		pinSeq := o.nextSeq
		now := o.nowLocked()
		o.mu.Unlock()
		target := &PinnedObservationTarget{
			RequestID:     reqID,
			ViewID:        q.ViewID,
			AppID:         q.AppID,
			NavEpoch:      q.NavEpoch,
			Origin:        q.Origin,
			Trust:         q.Trust,
			SourceLabel:   q.SourceLabel,
			ObjectID:      q.ObjectID,
			RangeLabel:    q.RangeLabel,
			SelectionKind: SelectionObject,
			LocalRefSeq:   pinSeq,
			Explicit:      true,
			QuotedText:    q.TextPreview,
			HintLabel:     fmt.Sprintf("已固定显式引用 · %s", q.SourceLabel),
			PinnedAt:      now,
		}
		o.storePinnedTarget(target)
		return clonePinnedTarget(target), nil
	}

	// Determine whether this message actually references the active side view.
	shouldBind := opts.BindToActiveView
	if !shouldBind && opts.AutoDetectDeixis {
		shouldBind = NeedsActiveViewReference(opts.MessageText)
	}
	if !shouldBind {
		// Ordinary chitchat: zero view binding, zero observation, zero screenshots (V2-22).
		return nil, nil
	}

	meta, err := o.snapshotViewByApp("")
	if err != nil {
		return nil, err
	}
	// In narrow single-column mode, the user returns from the active side App via
	// BackToChat() to type into the composer; the active side tab remains valid for
	// send-time deictic binding as long as it is the active non-closed tab.
	if !meta.active || meta.status == ViewStatusClosed {
		o.mu.Lock()
		o.metrics.HiddenViewBlockedCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, "no visible active view to bind", "请先切换到目标侧边 App 并选中内容。")
	}
	if meta.binding.Revoked || meta.status != ViewStatusReady {
		if meta.status == ViewStatusDegraded {
			return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "active side view is degraded", "WebView 当前不可用，请用文字或手动引用提供上下文。")
		}
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "active view binding is revoked", "页面已变化，请重新选择目标。")
	}

	o.mu.Lock()
	localRef := o.localFocus[meta.binding.ViewID]
	dismissed := o.dismissedSeq[meta.binding.ViewID]
	cancelled := o.cancelledSeq[meta.binding.ViewID]
	if localRef == nil || localRef.Seq <= dismissed || localRef.Seq <= cancelled ||
		localRef.NavEpoch != meta.binding.NavEpoch || localRef.Origin != meta.binding.Origin {
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "no valid local focus or selection in active view", "当前页面没有有效选区，请先选择目标或点击「引用选区」。")
	}
	refCopy := *localRef
	o.mu.Unlock()

	if refCopy.Sensitive || refCopy.RestrictedSubframe {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrSensitiveBlocked, ErrObserveSensitiveBlocked, "active focus is on a password/sensitive input or restricted subpage", "受限或敏感区域不可被自动观察，请改用文字说明或手动引用非敏感内容。")
	}
	if !refCopy.ReliablePreserve {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "platform cannot reliably preserve blur selection for this view", "当前平台无法可靠保留失焦选区，请在页面内点击「引用选区」或手动附加片段。")
	}

	hint := fmt.Sprintf("当前 %s 有选区", meta.title)
	if refCopy.SelectionKind == SelectionCaret {
		hint = fmt.Sprintf("当前 %s 有光标定位", meta.title)
	} else if refCopy.SelectionKind == SelectionObject && refCopy.ObjectID != "" {
		hint = fmt.Sprintf("当前 %s 选中对象 %s", meta.title, refCopy.ObjectID)
	}

	target := &PinnedObservationTarget{
		RequestID:        reqID,
		ViewID:           meta.binding.ViewID,
		AppID:            meta.appID,
		NavEpoch:         meta.binding.NavEpoch,
		Origin:           meta.binding.Origin,
		Trust:            meta.trust,
		SourceLabel:      meta.title,
		ObjectID:         refCopy.ObjectID,
		ControlKind:      refCopy.ControlKind,
		NodeID:           refCopy.NodeID,
		NodeFingerprint:  refCopy.NodeFingerprint,
		DocumentRevision: refCopy.DocumentRevision,
		SelectionKind:    refCopy.SelectionKind,
		StartOffset:      refCopy.StartOffset,
		EndOffset:        refCopy.EndOffset,
		RangeLabel:       refCopy.RangeLabel,
		LocalRefSeq:      refCopy.Seq,
		Explicit:         false,
		HintLabel:        hint,
		PinnedAt:         o.nowLockedSafe(),
	}
	o.storePinnedTarget(target)
	return clonePinnedTarget(target), nil
}

func (o *WebViewObserver) storePinnedTarget(t *PinnedObservationTarget) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.releasedRequests, t.RequestID)
	cp := *t
	o.pinnedRequests[t.RequestID] = &cp
}

func clonePinnedTarget(t *PinnedObservationTarget) *PinnedObservationTarget {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func (o *WebViewObserver) nowLockedSafe() time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.nowLocked()
}

// ReleaseRequest ends an observation request lifecycle, releasing the temporary
// pinned target and purging all short-lived screenshots tied to requestID (V2-23, webview.md §2.5).
func (o *WebViewObserver) ReleaseRequest(requestID string) {
	if strings.TrimSpace(requestID) == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.pinnedRequests, requestID)
	o.releasedRequests[requestID] = true
	for refID, item := range o.ephemeralImages {
		if item.ref.RequestID == requestID {
			delete(o.ephemeralImages, refID)
			if item.cacheKey != "" {
				delete(o.requestCacheIndex, requestID+"|"+item.cacheKey)
			}
		}
	}
}
