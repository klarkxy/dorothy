package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"dorothy/internal/persona"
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
	HintLabel        string
	PinnedAt         time.Time
}

// AppListEntry is the minimal read-only metadata returned by ObserveAppList
// (`doro app list`): active status, trust, canonical origin, and observation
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

// AppListResult is the output of ObserveAppList (`doro app list`).
type AppListResult struct {
	ActiveAppID string         `json:"active_app_id,omitempty"`
	Apps        []AppListEntry `json:"apps"`
	ObservedAt  time.Time      `json:"observed_at"`
}

// FocusObserveRequest requests on-demand focus/caret/selection reading (`doro app focus`).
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

// SnapshotObserveRequest requests a bounded visible DOM/a11y tree summary (`doro app snapshot`).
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
		sort.Strings(keys)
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

// ScreenshotObserveRequest requests an on-demand local or viewport capture (`doro app screenshot`).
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
	visible := active && sb.narrowShowingSide && panel.Status != ViewStatusClosed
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
	if !meta.active || !meta.visible {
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

// --- Observation primitive 1: ObserveAppList (`doro app list`) ---

// ObserveAppList returns approved open panels, active/visible state, and
// available observation modes with strictly zero page body, zero full URLs,
// and zero account/token leakage (webview.md §1).
func (o *WebViewObserver) ObserveAppList(ctx context.Context) (AppListResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return AppListResult{}, o.wrapContextErr(ctx.Err())
	}

	sb := o.sidebar
	sb.mu.Lock()
	activeAppID := sb.activeAppID
	metas := make([]*viewRuntimeMeta, 0, len(sb.openOrder))
	for _, appID := range sb.openOrder {
		if panel, ok := sb.panels[appID]; ok {
			metas = append(metas, o.panelToMetaLocked(panel))
		}
	}
	sb.mu.Unlock()

	o.mu.Lock()
	o.metrics.AppListCalls++
	now := o.nowLocked()
	entries := make([]AppListEntry, 0, len(metas))
	for _, m := range metas {
		modes := []ObservationMode{}
		if !m.binding.Revoked && m.status == ViewStatusReady && m.instance != nil && !m.instance.IsDestroyed() {
			modes = []ObservationMode{ObserveModeRef, ObserveModeFocus, ObserveModeSnapshot, ObserveModeScreenshot}
		}
		hasRef := false
		hint := ""
		if lr, ok := o.localFocus[m.binding.ViewID]; ok && lr != nil &&
			lr.NavEpoch == m.binding.NavEpoch && lr.Origin == m.binding.Origin &&
			lr.Seq > o.cancelledSeq[m.binding.ViewID] && lr.Seq > o.dismissedSeq[m.binding.ViewID] &&
			!lr.Sensitive && !lr.RestrictedSubframe {
			hasRef = true
			if lr.SelectionKind == SelectionRange {
				hint = "有选区"
			} else if lr.SelectionKind == SelectionCaret {
				hint = "有光标"
			} else if lr.ObjectID != "" {
				hint = "已选中对象"
			}
		}
		entries = append(entries, AppListEntry{
			ViewID:           m.binding.ViewID,
			AppID:            m.appID,
			Title:            m.title,
			Trust:            m.trust,
			Origin:           m.binding.Origin, // canonical origin only, never full URL path/query
			Status:           m.status,
			Active:           m.active,
			Visible:          m.visible,
			HasLocalFocusRef: hasRef,
			HasSelectionHint: hint,
			ObservationModes: modes,
			DegradedReason:   m.degradedReason,
		})
	}
	o.mu.Unlock()

	return AppListResult{
		ActiveAppID: activeAppID,
		Apps:        entries,
		ObservedAt:  now,
	}, nil
}

// --- Shared target & binding validation ---

func (o *WebViewObserver) resolveAndValidateTarget(pinned *PinnedObservationTarget, appID, expectedViewID string, expectedEpoch uint64, expectedOrigin string, requireVisible bool) (*viewRuntimeMeta, error) {
	var meta *viewRuntimeMeta

	if pinned != nil {
		// Verify request wasn't released or invalidated by selection cancel/dismiss.
		o.mu.Lock()
		released := o.releasedRequests[pinned.RequestID]
		cancelledAt := o.cancelledSeq[pinned.ViewID]
		dismissedAt := o.dismissedSeq[pinned.ViewID]
		o.mu.Unlock()

		if released {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned observation request was already released", "该请求已结束，请重新发起定位。")
		}
		if pinned.LocalRefSeq > 0 && (pinned.LocalRefSeq <= cancelledAt || pinned.LocalRefSeq <= dismissedAt) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "selection was cancelled or dismissed after pinning", "原选区已取消或移除，请重新选择目标。")
		}

		m, liveBinding, open := o.snapshotViewByID(pinned.ViewID)
		if !open || m == nil || liveBinding == nil || liveBinding.Revoked || m.binding.Revoked || m.status == ViewStatusClosed {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned view was closed or revoked", "原视图已关闭或权限失效，请重新打开并选择目标。")
		}
		if m.binding.ViewID != pinned.ViewID || m.binding.NavEpoch != pinned.NavEpoch {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned view navigated or reloaded (nav epoch mismatch)", "页面已刷新或导航，原引用已失效，请重新选择。")
		}
		if m.binding.Origin == "" || m.binding.Origin != pinned.Origin {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "pinned view origin changed", "页面来源已变化，已拒绝跨源读取，请重新定位。")
		}
		meta = m
	} else {
		m, err := o.snapshotViewByApp(appID)
		if err != nil {
			return nil, err
		}
		if !m.active || !m.visible {
			o.mu.Lock()
			o.metrics.HiddenViewBlockedCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, fmt.Sprintf("view %q is hidden or in background", m.appID), "后台或隐藏视图不可静默观察，请先切换到该视图。")
		}
		meta = m
	}

	if expectedViewID != "" && expectedViewID != meta.binding.ViewID {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view_id mismatch", "视图实例已变化，请重新定位。")
	}
	if expectedEpoch != 0 && expectedEpoch != meta.binding.NavEpoch {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "nav_epoch mismatch", "页面代次已变化，请重新定位。")
	}
	if expectedOrigin != "" {
		normExp, ok := NormalizeOrigin(expectedOrigin)
		if !ok || normExp != meta.binding.Origin {
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "expected origin mismatch", "页面来源不匹配，已拒绝读取。")
		}
	}

	if meta.status == ViewStatusDegraded {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview backend unavailable or view degraded", "当前 WebView 不可用，请改用文字说明或手动引用。")
	}
	if meta.binding.Revoked || meta.status == ViewStatusClosed {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view channel revoked", "视图授权已收回，请重新打开并定位。")
	}
	if meta.instance == nil || meta.instance.IsDestroyed() {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview backend unavailable or view degraded", "当前 WebView 不可用，请改用文字说明或手动引用。")
	}
	if requireVisible && (!meta.active || !meta.visible) {
		o.mu.Lock()
		o.metrics.HiddenViewBlockedCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, "target view is currently hidden or not foreground", "目标视图当前不可见，无法安全截取或读取后台画面。")
	}

	// Cross-origin defense in depth: verify the mounted instance's current URL
	// still matches the host-issued ViewBinding origin.
	if meta.binding.Origin == "" {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "view binding has empty origin", "视图来源无效，已拒绝读取。")
	}
	if instURL := strings.TrimSpace(meta.instance.URL()); instURL != "" {
		normInst, ok := NormalizeOrigin(instURL)
		if !ok || normInst != meta.binding.Origin {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("live instance URL %q diverges from bound origin %q", instURL, meta.binding.Origin), "页面已发生跨源跳转，已阻止读取。")
		}
	}

	return meta, nil
}

// revalidateAfterIO prevents TOCTOU leaks if the view closed, navigated,
// refreshed, or had its selection cancelled while Eval or CapturePage was in flight.
func (o *WebViewObserver) revalidateAfterIO(before *viewRuntimeMeta, pinned *PinnedObservationTarget, requireVisible bool) error {
	after, liveBinding, open := o.snapshotViewByID(before.binding.ViewID)
	if !open || after == nil || liveBinding == nil || liveBinding.Revoked || after.binding.Revoked || after.status != ViewStatusReady {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view closed or revoked during observation", "观察期间视图已关闭或失效，请重新定位。")
	}
	if after.binding.NavEpoch != before.binding.NavEpoch || after.binding.Origin != before.binding.Origin {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view navigated or reloaded during observation", "观察期间页面已变化，结果已丢弃，请重新选择。")
	}
	if requireVisible && (!after.active || !after.visible) {
		o.mu.Lock()
		o.metrics.HiddenViewBlockedCount++
		o.mu.Unlock()
		return newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, "view became hidden during observation", "观察期间视图切入后台，已丢弃结果。")
	}
	if pinned != nil {
		o.mu.Lock()
		released := o.releasedRequests[pinned.RequestID]
		cancelledAt := o.cancelledSeq[pinned.ViewID]
		dismissedAt := o.dismissedSeq[pinned.ViewID]
		o.mu.Unlock()
		if released || (pinned.LocalRefSeq > 0 && (pinned.LocalRefSeq <= cancelledAt || pinned.LocalRefSeq <= dismissedAt)) {
			o.bumpExpired()
			return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "selection cancelled or request released during observation", "选区已取消或请求已释放，已丢弃结果。")
		}
	}
	if after.instance == nil || after.instance.IsDestroyed() {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview instance destroyed during observation", "视图实例已销毁，请重新打开。")
	}
	if instURL := strings.TrimSpace(after.instance.URL()); instURL != "" {
		normInst, ok := NormalizeOrigin(instURL)
		if !ok || normInst != before.binding.Origin {
			o.bumpExpired()
			return newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "instance origin diverged during observation", "观察期间页面发生跨源跳转，已丢弃结果。")
		}
	}
	return nil
}

func (o *WebViewObserver) bumpExpired() {
	o.mu.Lock()
	o.metrics.ExpiredRefCount++
	o.mu.Unlock()
}

func (o *WebViewObserver) wrapContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		o.mu.Lock()
		o.metrics.TimeoutCount++
		o.mu.Unlock()
		return newObserveError(ObserveErrTimeout, ErrObserveTimeout, "observation query timed out; stale or new selection will not be substituted", "查询超时，未改用新的选区，请重新定位后重试。")
	}
	return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, fmt.Sprintf("observation cancelled: %v", err), "观察已取消，请重新发起。")
}

func (o *WebViewObserver) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	o.mu.Lock()
	d := o.timeout
	o.mu.Unlock()
	if d <= 0 {
		d = DefaultObserveTimeout
	}
	return context.WithTimeout(ctx, d)
}

func (o *WebViewObserver) evalWithContext(ctx context.Context, inst WebViewInstance, script string) (any, error) {
	runCtx, cancel := o.withTimeout(ctx)
	defer cancel()

	type evalRes struct {
		val any
		err error
	}
	ch := make(chan evalRes, 1)
	go func() {
		v, err := inst.Eval(script)
		ch <- evalRes{val: v, err: err}
	}()

	select {
	case <-runCtx.Done():
		return nil, o.wrapContextErr(runCtx.Err())
	case res := <-ch:
		return res.val, res.err
	}
}

func (o *WebViewObserver) captureWithContext(ctx context.Context, inst WebViewInstance) ([]byte, error) {
	runCtx, cancel := o.withTimeout(ctx)
	defer cancel()

	type capRes struct {
		data []byte
		err  error
	}
	ch := make(chan capRes, 1)
	go func() {
		b, err := inst.CapturePage()
		ch <- capRes{data: b, err: err}
	}()

	select {
	case <-runCtx.Done():
		return nil, o.wrapContextErr(runCtx.Err())
	case res := <-ch:
		return res.data, res.err
	}
}

// --- Observation primitive 2: ObserveFocus (`doro app focus`) ---

// ObserveFocus reads the active or pinned target's role, label, caret/range
// selection, and bounded surrounding text strictly on demand without invoking
// any TS Bridge or dedicated App Context (webview.md §1, V2-23, V2-26, V2-27, V2-28, V2-31).
func (o *WebViewObserver) ObserveFocus(ctx context.Context, req FocusObserveRequest) (*FocusObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, req.RequireVisible)
	if err != nil {
		return nil, err
	}

	o.mu.Lock()
	o.metrics.ContextRequests++
	o.metrics.FocusCalls++
	o.mu.Unlock()

	maxSel := req.MaxSelectionRunes
	if maxSel <= 0 {
		maxSel = DefaultFocusSelectionMaxRunes
	}
	maxCtx := req.MaxContextRunes
	if maxCtx <= 0 {
		maxCtx = DefaultFocusContextRunes
	}

	targetNodeID := ""
	if req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}
	script := BuildFocusProbeJS(targetNodeID, req.IncludeContext, maxSel, maxCtx)
	rawVal, err := o.evalWithContext(ctx, meta.instance, script)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		if errors.Is(err, ErrViewChannelRevoked) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview channel revoked during focus query", "视图已关闭，请重新定位。")
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("focus probe failed: %v", err), "无法从该页面读取焦点，请使用「引用选区」或手动粘贴片段。")
	}

	if err := o.revalidateAfterIO(meta, req.Pinned, req.RequireVisible); err != nil {
		return nil, err
	}

	probe, err := decodeFocusProbe(rawVal)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid focus probe response: %v", err), "该页面不支持通用选区探测，请手动引用或粘贴片段。")
	}

	// Fail-closed: verify reported document origin strictly matches ViewBinding origin (anti-cross-origin/opaque leak).
	if normProbe, ok := NormalizeOrigin(probe.Origin); !ok || normProbe != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("probe origin %q != bound origin %q", probe.Origin, meta.binding.Origin), "检测到跨源或无效来源内容，已阻止导出。")
	}

	if probe.Unsupported {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "page/platform reported unsupported focus preservation", "平台不支持可靠保留选区，请点击「引用选区」或手动附加。")
	}
	if probe.RestrictedSubframe || probe.ControlKind == ControlRestrictedSubframe {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrAccessDenied, ErrObserveAccessDenied, "focused target is inside a restricted or cross-origin subpage", "受限子页面禁止自动读取，请改用文字说明或手动引用非敏感内容。")
	}
	if probe.Sensitive || probe.ControlKind == ControlPassword || IsSensitiveField("", probe.InputType, probe.Autocomplete, probe.FieldName, probe.NodeID, probe.Label, probe.Role, false) {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrSensitiveBlocked, ErrObserveSensitiveBlocked, "focused target is a password/token/secret input", "密码、令牌等敏感字段不会送入模型，请改用文字说明。")
	}
	if probe.NodeMissing {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "pinned target node no longer exists in DOM", "目标节点已被替换或移除，请重新选择。")
	}

	// If pinned, strictly verify target node identity, fingerprint, revision, and
	// selection range did not drift, vanish, or get replaced (fail-closed, V2-26, V2-28).
	if req.Pinned != nil {
		if req.Pinned.NodeID != "" && probe.NodeID != req.Pinned.NodeID {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, fmt.Sprintf("target node changed from %q to %q", req.Pinned.NodeID, probe.NodeID), "目标节点已变化，已阻止指向新选区，请重新定位。")
		}
		if req.Pinned.NodeFingerprint != "" && probe.NodeFingerprint != req.Pinned.NodeFingerprint {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "target node fingerprint changed or omitted (node replaced or version unknown)", "目标节点已替换或版本不一致，请重新选择。")
		}
		if req.Pinned.DocumentRevision != "" && probe.DocumentRevision != req.Pinned.DocumentRevision {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "document revision changed or omitted since selection was pinned", "页面内容版本已变化，请重新确认选区。")
		}
		if req.Pinned.SelectionKind == SelectionRange && probe.SelectionKind == SelectionNone {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned selection was cleared in page", "原选区已被清空，请重新选择。")
		}
		if !req.Pinned.Explicit && (req.Pinned.SelectionKind == SelectionRange || req.Pinned.SelectionKind == SelectionCaret) {
			if probe.SelectionKind != req.Pinned.SelectionKind ||
				probe.StartOffset != req.Pinned.StartOffset ||
				probe.EndOffset != req.Pinned.EndOffset {
				o.bumpExpired()
				return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, fmt.Sprintf("selection range drifted from %s(%d..%d) to %s(%d..%d)", req.Pinned.SelectionKind, req.Pinned.StartOffset, req.Pinned.EndOffset, probe.SelectionKind, probe.StartOffset, probe.EndOffset), "原选区范围已变化，未改用新的选区，请重新定位。")
			}
		}
	}

	if probe.SelectionKind == SelectionNone && strings.TrimSpace(probe.SelectedText) == "" && strings.TrimSpace(probe.ObjectID) == "" {
		return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "no active selection or caret found", "页面当前没有有效选区或光标，请先选择内容。")
	}

	// Sanitize, redact inline secrets, and bound selection + context runes.
	selText, redacted1 := ScrubSensitiveTokens(probe.SelectedText)
	selBounded, selTrunc, selOmitted := boundRunes(selText, maxSel)

	beforeText, afterText := "", ""
	redacted2, redacted3 := false, false
	ctxTrunc := false
	ctxOmitted := 0
	if req.IncludeContext {
		beforeText, redacted2 = ScrubSensitiveTokens(probe.BeforeContext)
		afterText, redacted3 = ScrubSensitiveTokens(probe.AfterContext)
		var bt, at bool
		var bo, ao int
		beforeText, bt, bo = boundTailRunes(beforeText, maxCtx)
		afterText, at, ao = boundRunes(afterText, maxCtx)
		ctxTrunc = bt || at
		ctxOmitted = bo + ao
	}

	res := &FocusObserveResult{
		ViewID:               meta.binding.ViewID,
		AppID:                meta.appID,
		NavEpoch:             meta.binding.NavEpoch,
		Origin:               meta.binding.Origin,
		Trust:                meta.trust,
		SourceLabel:          meta.title,
		ObjectID:             strings.TrimSpace(probe.ObjectID),
		NodeID:               strings.TrimSpace(probe.NodeID),
		NodeFingerprint:      strings.TrimSpace(probe.NodeFingerprint),
		ControlKind:          probe.ControlKind,
		Role:                 strings.TrimSpace(probe.Role),
		Label:                truncateRunes(strings.TrimSpace(probe.Label), 120),
		SelectionKind:        probe.SelectionKind,
		StartOffset:          probe.StartOffset,
		EndOffset:            probe.EndOffset,
		RangeLabel:           strings.TrimSpace(probe.RangeLabel),
		SelectedText:         selBounded,
		BeforeContext:        beforeText,
		AfterContext:         afterText,
		Truncated:            selTrunc || ctxTrunc,
		OmittedRunes:         selOmitted + ctxOmitted,
		RedactedSecrets:      redacted1 || redacted2 || redacted3,
		UntrustedExternal:    meta.trust == AppTrustExternal,
		NotMasterInstruction: true,
		NotWriteConfirmation: true,
		ObservedAt:           o.nowLockedSafe(),
	}
	if res.ObjectID == "" && req.Pinned != nil {
		res.ObjectID = req.Pinned.ObjectID
	}
	if res.Role == "" {
		res.Role = string(res.ControlKind)
	}
	return res, nil
}

// --- Observation primitive 3: ObserveSnapshot (`doro app snapshot`) ---

// ObserveSnapshot extracts a bounded, visible structured DOM/accessibility tree
// summary around the target or viewport, redacting sensitive/restricted nodes,
// omitting scripts/styles/hidden elements, reporting virtual list clipping, and
// flagging duplicate action labels while forbidding coordinate writes (V2-29, V2-31).
func (o *WebViewObserver) ObserveSnapshot(ctx context.Context, req SnapshotObserveRequest) (*SnapshotObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, req.RequireVisible)
	if err != nil {
		return nil, err
	}

	o.mu.Lock()
	o.metrics.ContextRequests++
	o.metrics.SnapshotCalls++
	o.mu.Unlock()

	limits := req.Limits.withDefaults()
	scope := req.Scope
	if scope == "" {
		scope = SnapshotScopeAroundTarget
	}
	targetNodeID := strings.TrimSpace(req.TargetNodeID)
	if targetNodeID == "" && req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}

	script := BuildSnapshotProbeJS(scope, targetNodeID, limits)
	rawVal, err := o.evalWithContext(ctx, meta.instance, script)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		if errors.Is(err, ErrViewChannelRevoked) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview channel revoked during snapshot", "视图已关闭，请重新定位。")
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("snapshot probe failed: %v", err), "无法提取该页面结构，请改用文字描述或显式引用。")
	}

	if err := o.revalidateAfterIO(meta, req.Pinned, req.RequireVisible); err != nil {
		return nil, err
	}

	probe, err := decodeSnapshotProbe(rawVal)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid snapshot probe response: %v", err), "页面结构输出无法解析，请改用文字说明。")
	}

	if normProbe, ok := NormalizeOrigin(probe.Origin); !ok || normProbe != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("snapshot origin %q != bound origin %q", probe.Origin, meta.binding.Origin), "检测到跨源或无效来源结构数据，已阻止导出。")
	}
	if req.Pinned != nil && targetNodeID != "" && scope == SnapshotScopeAroundTarget && !probe.TargetFound {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, fmt.Sprintf("pinned target node %q no longer exists for around-target snapshot", targetNodeID), "目标节点已被替换或移除，请重新定位。")
	}

	res := &SnapshotObserveResult{
		ViewID:                   meta.binding.ViewID,
		AppID:                    meta.appID,
		NavEpoch:                 meta.binding.NavEpoch,
		Origin:                   meta.binding.Origin,
		Trust:                    meta.trust,
		Scope:                    scope,
		CoordinateWriteForbidden: true,
		UntrustedExternal:        meta.trust == AppTrustExternal,
		NotMasterInstruction:     true,
		NotWriteConfirmation:     true,
		ObservedAt:               o.nowLockedSafe(),
	}

	state := &snapshotBuildState{
		limits:       limits,
		labelCounts:  make(map[string]int),
		virtualLists: nil,
	}

	res.Nodes = sanitizeSnapshotNodes(probe.Nodes, 1, "", "", "", "", state)
	// Second pass: mark duplicate/ambiguous interactive action labels (V2-29).
	ambiguous := make(map[string]int)
	for lbl, cnt := range state.labelCounts {
		if cnt > 1 {
			ambiguous[lbl] = cnt
		}
	}
	if len(ambiguous) > 0 {
		markAmbiguousSnapshotNodes(res.Nodes, ambiguous)
		res.AmbiguousLabels = ambiguous
	}

	res.Clip = SnapshotClipInfo{
		NodeCount:       state.nodeCount,
		MaxDepthReached: state.maxDepthReached,
		Truncated:       state.depthClipped || state.nodeClipped || state.byteClipped || len(state.virtualLists) > 0,
		DepthClipped:    state.depthClipped,
		NodeClipped:     state.nodeClipped,
		ByteClipped:     state.byteClipped,
		OmittedNodes:    state.omittedNodes,
		TotalBytes:      state.totalBytes,
		VirtualLists:    state.virtualLists,
	}
	res.RedactedSensitiveCount = state.redactedSensitive
	res.RestrictedSubframeCount = state.restrictedSubframes
	return res, nil
}

type snapshotBuildState struct {
	limits              SnapshotLimits
	nodeCount           int
	maxDepthReached     int
	totalBytes          int
	omittedNodes        int
	depthClipped        bool
	nodeClipped         bool
	byteClipped         bool
	redactedSensitive   int
	restrictedSubframes int
	labelCounts         map[string]int
	virtualLists        []VirtualListClip
}

func isOmittedDOMTag(tag string) bool {
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "script", "style", "noscript", "template", "meta", "link", "head":
		return true
	default:
		return false
	}
}

func isInteractiveRole(role, tag string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "button", "link", "menuitem", "tab", "checkbox", "radio", "switch", "option":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "button", "a", "select":
		return true
	}
	return false
}

func sanitizeSnapshotNodes(raws []RawSnapshotNode, depth int, parentPath, colLabel, cardID, cardTitle string, st *snapshotBuildState) []SnapshotNode {
	if len(raws) == 0 {
		return nil
	}
	if depth > st.limits.MaxDepth {
		st.depthClipped = true
		st.omittedNodes += len(raws)
		return nil
	}

	out := make([]SnapshotNode, 0, len(raws))
	for _, raw := range raws {
		if raw.Hidden || isOmittedDOMTag(raw.Tag) {
			continue
		}
		if st.nodeCount >= st.limits.MaxNodes {
			st.nodeClipped = true
			st.omittedNodes++
			continue
		}

		// Restricted / cross-origin iframe: emit safe placeholder with zero inner DOM (V2-31).
		if raw.RestrictedSubframe {
			st.restrictedSubframes++
			placeholder := SnapshotNode{
				NodeID:           raw.NodeID,
				Role:             "iframe",
				Tag:              "iframe",
				Label:            "[受限/跨源子页面已省略]",
				Restricted:       true,
				WritableByCoords: false,
			}
			estBytes := 64
			if st.totalBytes+estBytes > st.limits.MaxTotalBytes {
				st.byteClipped = true
				st.omittedNodes++
				break
			}
			st.totalBytes += estBytes
			st.nodeCount++
			if depth > st.maxDepthReached {
				st.maxDepthReached = depth
			}
			out = append(out, placeholder)
			continue
		}

		sensitive := raw.Sensitive || IsSensitiveField(raw.Tag, raw.InputType, raw.Autocomplete, raw.FieldName, raw.NodeID, raw.Label, raw.Role, false)

		curCol := colLabel
		if strings.TrimSpace(raw.ColumnLabel) != "" {
			curCol, _ = ScrubSensitiveTokens(strings.TrimSpace(raw.ColumnLabel))
		}
		curCardID := cardID
		if strings.TrimSpace(raw.CardID) != "" {
			curCardID = strings.TrimSpace(raw.CardID)
		}
		curCardTitle := cardTitle
		if strings.TrimSpace(raw.CardTitle) != "" {
			curCardTitle, _ = ScrubSensitiveTokens(strings.TrimSpace(raw.CardTitle))
		}

		role := strings.TrimSpace(raw.Role)
		if role == "" {
			role = strings.ToLower(strings.TrimSpace(raw.Tag))
		}
		if role == "" {
			role = "generic"
		}

		label := strings.TrimSpace(raw.Label)
		text := ""
		if sensitive {
			st.redactedSensitive++
			if label != "" {
				label = "[敏感字段]"
			}
			text = "[REDACTED]"
		} else {
			label, _ = ScrubSensitiveTokens(label)
			label = truncateRunes(label, 120)
			cleanText, _ := ScrubSensitiveTokens(strings.TrimSpace(raw.Text))
			text, _, _ = boundRunes(cleanText, st.limits.MaxTextPerNode)
		}

		seg := role
		if raw.NodeID != "" {
			seg += "#" + raw.NodeID
		} else if curCardID != "" && raw.CardID != "" {
			seg += "[" + curCardID + "]"
		} else if label != "" {
			seg += "[" + label + "]"
		}
		nodePath := seg
		if parentPath != "" {
			nodePath = parentPath + "/" + seg
		}

		estBytes := len(role) + len(label) + len(text) + len(nodePath) + len(curCol) + len(curCardID) + 32
		if st.totalBytes+estBytes > st.limits.MaxTotalBytes {
			st.byteClipped = true
			st.omittedNodes++
			break
		}
		st.totalBytes += estBytes
		st.nodeCount++
		if depth > st.maxDepthReached {
			st.maxDepthReached = depth
		}

		var vlCopy *VirtualListClip
		if raw.VirtualList != nil {
			cp := *raw.VirtualList
			if cp.RangeSummary == "" && cp.TotalItems > 0 {
				cp.RangeSummary = fmt.Sprintf("items %d..%d of %d", cp.VisibleStart, cp.VisibleEnd, cp.TotalItems)
			}
			if cp.OmittedBefore == 0 && cp.VisibleStart > 1 {
				cp.OmittedBefore = cp.VisibleStart - 1
			}
			if cp.OmittedAfter == 0 && cp.TotalItems > cp.VisibleEnd && cp.VisibleEnd > 0 {
				cp.OmittedAfter = cp.TotalItems - cp.VisibleEnd
			}
			if cp.Label == "" {
				cp.Label = label
			}
			vlCopy = &cp
			st.virtualLists = append(st.virtualLists, cp)
		}

		if !sensitive && isInteractiveRole(role, raw.Tag) {
			actionKey := strings.TrimSpace(label)
			if actionKey == "" {
				actionKey = strings.TrimSpace(text)
			}
			if actionKey != "" {
				st.labelCounts[actionKey]++
			}
		}

		node := SnapshotNode{
			NodeID:            strings.TrimSpace(raw.NodeID),
			Role:              role,
			Tag:               strings.ToLower(strings.TrimSpace(raw.Tag)),
			Label:             label,
			Text:              text,
			Selected:          raw.Selected,
			Focused:           raw.Focused,
			Disabled:          raw.Disabled,
			ColumnLabel:       curCol,
			CardID:            curCardID,
			CardTitle:         curCardTitle,
			NodePath:          nodePath,
			WritableByCoords:  false,
			SensitiveRedacted: sensitive,
			VirtualList:       vlCopy,
		}

		// Do not descend into sensitive containers.
		if !sensitive && len(raw.Children) > 0 {
			node.Children = sanitizeSnapshotNodes(raw.Children, depth+1, nodePath, curCol, curCardID, curCardTitle, st)
		}
		out = append(out, node)
	}
	return out
}

func markAmbiguousSnapshotNodes(nodes []SnapshotNode, ambiguous map[string]int) {
	for i := range nodes {
		n := &nodes[i]
		if !n.SensitiveRedacted && isInteractiveRole(n.Role, n.Tag) {
			key := strings.TrimSpace(n.Label)
			if key == "" {
				key = strings.TrimSpace(n.Text)
			}
			if cnt, ok := ambiguous[key]; ok && cnt > 1 {
				n.AmbiguousLabel = true
				n.DisambiguationHint = fmt.Sprintf("存在 %d 个同名「%s」操作，请按卡片/任务 ID（%s）核实唯一对象，禁止按坐标直接写入", cnt, key, n.CardID)
			}
		}
		if len(n.Children) > 0 {
			markAmbiguousSnapshotNodes(n.Children, ambiguous)
		}
	}
}

// --- Observation primitive 4: ObserveScreenshot (`doro app screenshot`) ---

// ObserveScreenshot captures a cropped local element/region or visible viewport
// PNG strictly from the specified visible WebView, verifying Agent vision
// capability, zoom/HiDPI coordinate mapping, sensitive-region masking or
// fail-closed refusal, bounded output size, and short-lived ephemeral storage
// (webview.md §3-§4, V2-30, V2-31).
func (o *WebViewObserver) ObserveScreenshot(ctx context.Context, req ScreenshotObserveRequest) (*ScreenshotObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	// Gate 1: Vision capability check BEFORE touching WebView capture (V2-31, webview.md §3).
	if !req.Agent.SupportsVision {
		o.mu.Lock()
		o.metrics.NoVisionBlockedCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrNoVision, ErrObserveNoVision, "current agent does not support image/vision input", "当前 Agent 无视觉能力，已跳过截图；请改用选区文本、精简结构或手动描述。")
	}

	// Gate 2: Strict view binding + visibility check (NEVER capture background/hidden/closed/revoked views!).
	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, true)
	if err != nil {
		return nil, err
	}

	scope := req.Scope
	if scope == "" {
		scope = ScreenshotScopeElement
	}
	targetNodeID := strings.TrimSpace(req.TargetNodeID)
	if targetNodeID == "" && req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}

	start := time.Now()
	o.mu.Lock()
	o.metrics.ContextRequests++
	o.mu.Unlock()

	// Step 1: Query read-only geometry, zoom/DPR, dynamic flag, and sensitive/restricted regions.
	layoutScript := BuildLayoutProbeJS(scope, targetNodeID)
	rawLayout, err := o.evalWithContext(ctx, meta.instance, layoutScript)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("layout probe failed: %v", err), "无法获取目标截图边界，请改用文字或手动引用。")
	}
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	layout, err := decodeLayoutProbe(rawLayout)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid layout probe response: %v", err), "无法解析视图布局信息，请改用文字路径。")
	}

	if normLayout, ok := NormalizeOrigin(layout.Origin); !ok || normLayout != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("layout probe origin %q != bound origin %q", layout.Origin, meta.binding.Origin), "检测到跨源或无效来源页面，已拒绝截图。")
	}

	// Gate 3: Never bypass authorization or sensitive-field blocks via screenshot (V2-31).
	if layout.TargetSensitive || layout.TargetRestricted || layout.ProtectedMedia {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrAccessDenied, ErrObserveAccessDenied, "target is sensitive, restricted subpage, or protected media; cannot bypass via screenshot", "受限子页面、密码框或受保护媒体不可通过截图绕过授权，请改用文字说明或手动引用非敏感区域。")
	}

	// Determine target logical crop rect (CSS pixels relative to visible viewport).
	viewportRect := RectF{X: 0, Y: 0, W: layout.ViewportLogicalW, H: layout.ViewportLogicalH}
	var cropLogical RectF
	padding := req.PaddingCSS
	if padding < 0 {
		padding = DefaultScreenshotPaddingCSS
	}
	if scope == ScreenshotScopeElement {
		if req.ExplicitLogicalRect != nil && !req.ExplicitLogicalRect.Empty() {
			cropLogical = *req.ExplicitLogicalRect
		} else if layout.TargetFound && !layout.TargetLogicalRect.Empty() {
			cropLogical = layout.TargetLogicalRect
		} else {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "element crop requested but target bounds are unavailable or scrolled out of view", "未找到可见目标边界，请重新定位或改用结构摘要。")
		}
		if padding > 0 {
			cropLogical = RectF{
				X: cropLogical.X - padding,
				Y: cropLogical.Y - padding,
				W: cropLogical.W + 2*padding,
				H: cropLogical.H + 2*padding,
			}
		}
		if !viewportRect.Empty() {
			cropLogical = intersectRectF(cropLogical, viewportRect)
		}
		if cropLogical.Empty() {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "target element lies completely outside visible WebView viewport", "目标不在当前可见区域内，请滚动至可见后再试。")
		}
	} else {
		cropLogical = viewportRect
	}

	// Gate 4: Check intersecting sensitive/restricted regions; refuse fail-closed if unmaskable (V2-31).
	var intersectingSensitive []SensitiveRegion
	var maskSigParts []string
	for _, sr := range layout.SensitiveRegions {
		intersects := sr.LogicalRect.Empty() || cropLogical.Empty() || cropLogical.Intersects(sr.LogicalRect)
		if !intersects {
			continue
		}
		if !sr.CanReliablyMask || sr.LogicalRect.Empty() {
			o.mu.Lock()
			o.metrics.UnmaskableBlockedCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrUnmaskable, ErrObserveUnmaskable, fmt.Sprintf("sensitive region (%s) intersects screenshot and cannot be reliably masked", sr.Kind), "画面包含无法可靠遮挡的敏感或受限区域，已放弃截图；请改用文字说明或手动引用非敏感片段。")
		}
		intersectingSensitive = append(intersectingSensitive, sr)
		maskSigParts = append(maskSigParts, fmt.Sprintf("%s:%.1f,%.1f,%.1f,%.1f", sr.Kind, sr.LogicalRect.X, sr.LogicalRect.Y, sr.LogicalRect.W, sr.LogicalRect.H))
	}

	zoom := layout.ZoomFactor
	if zoom <= 0 {
		zoom = meta.instance.ZoomFactor()
	}
	if zoom <= 0 {
		zoom = 1.0
	}
	dpr := layout.DevicePixelRatio
	if dpr <= 0 {
		dpr = 1.0
	}
	maxOutW := req.MaxOutputWidth
	if maxOutW <= 0 {
		maxOutW = DefaultScreenshotMaxW
	}
	maxOutH := req.MaxOutputHeight
	if maxOutH <= 0 {
		maxOutH = DefaultScreenshotMaxH
	}

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" && req.Pinned != nil {
		reqID = req.Pinned.RequestID
	}

	sort.Strings(maskSigParts)
	cacheKey := fmt.Sprintf("%s|%d|%s|%s|%s|%.1f,%.1f,%.1f,%.1f|z=%.2f|dpr=%.2f|max=%dx%d|masks=%s",
		meta.binding.ViewID, meta.binding.NavEpoch, meta.binding.Origin,
		layout.FrameRevision, scope,
		cropLogical.X, cropLogical.Y, cropLogical.W, cropLogical.H,
		zoom, dpr, maxOutW, maxOutH, strings.Join(maskSigParts, ";"))

	// Reject already-released requests before cache lookup or capture (Finding #4).
	if reqID != "" {
		o.mu.Lock()
		released := o.releasedRequests[reqID]
		o.mu.Unlock()
		if released {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was already released", "该请求已结束，请重新发起定位。")
		}
	}

	// Reuse check: strictly within the same request, only when frame revision is
	// proven static and unchanged (webview.md §3).
	if req.AllowReuseWithinRequest && reqID != "" && !layout.DynamicContent && layout.FrameRevision != "" {
		o.mu.Lock()
		if o.releasedRequests[reqID] {
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was released before cache lookup", "该请求已结束，请重新发起定位。")
		}
		now := o.nowLocked()
		o.purgeExpiredScreenshotsLocked(now)
		if existingRefID, ok := o.requestCacheIndex[reqID+"|"+cacheKey]; ok {
			if item, ok2 := o.ephemeralImages[existingRefID]; ok2 && now.Before(item.ref.ExpiresAt) {
				o.metrics.ScreenshotCacheHits++
				refCopy := item.ref
				cachedMetrics := item.metrics
				cachedMetrics.CaptureCount = 0
				cachedMetrics.CacheHit = true
				cachedMetrics.Duration = time.Since(start)
				o.mu.Unlock()
				return &ScreenshotObserveResult{
					Ref:                  refCopy,
					Metrics:              cachedMetrics,
					UntrustedExternal:    meta.trust == AppTrustExternal,
					NotMasterInstruction: true,
					NotWriteConfirmation: true,
				}, nil
			}
		}
		o.mu.Unlock()
	}

	// Step 2: Capture raw visible WebView surface PNG.
	rawPNG, err := o.captureWithContext(ctx, meta.instance)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, fmt.Sprintf("capture page failed: %v", err), "无法截取当前视图画面，请改用文字或结构摘要。")
	}

	// Re-validate view binding after capture (TOCTOU guard).
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	srcImg, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("decode captured PNG: %v", err), "截图编码异常，请改用文字路径。")
	}

	srcBounds := srcImg.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "captured PNG is empty", "截图为空，请改用文字路径。")
	}

	// Map CSS viewport coords -> captured physical pixel coords.
	scaleX := zoom * dpr
	scaleY := zoom * dpr
	if layout.ViewportLogicalW > 0 && layout.ViewportLogicalH > 0 {
		scaleX = float64(srcW) / layout.ViewportLogicalW
		scaleY = float64(srcH) / layout.ViewportLogicalH
	}

	var physRect image.Rectangle
	if scope == ScreenshotScopeViewport || cropLogical.Empty() {
		physRect = srcBounds
		if cropLogical.Empty() {
			cropLogical = RectF{X: 0, Y: 0, W: float64(srcW) / scaleX, H: float64(srcH) / scaleY}
		}
	} else {
		x0 := srcBounds.Min.X + int(math.Floor(cropLogical.X*scaleX))
		y0 := srcBounds.Min.Y + int(math.Floor(cropLogical.Y*scaleY))
		x1 := srcBounds.Min.X + int(math.Ceil((cropLogical.X+cropLogical.W)*scaleX))
		y1 := srcBounds.Min.Y + int(math.Ceil((cropLogical.Y+cropLogical.H)*scaleY))
		physRect = image.Rect(x0, y0, x1, y1).Intersect(srcBounds)
		if physRect.Empty() {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "mapped crop rectangle is empty after clamping to visible WebView bounds", "目标裁剪区超出可见区域，请重新定位。")
		}
	}

	// Crop strictly within the single WebView's visible surface.
	cropped := cropToNRGBA(srcImg, physRect)

	// Mask intersecting sensitive regions BEFORE downscaling so no sensitive pixels bleed!
	var maskedKinds []string
	maskColor := color.NRGBA{R: 30, G: 27, B: 32, A: 255}
	for _, sr := range intersectingSensitive {
		mx0 := srcBounds.Min.X + int(math.Floor(sr.LogicalRect.X*scaleX)) - physRect.Min.X
		my0 := srcBounds.Min.Y + int(math.Floor(sr.LogicalRect.Y*scaleY)) - physRect.Min.Y
		mx1 := srcBounds.Min.X + int(math.Ceil((sr.LogicalRect.X+sr.LogicalRect.W)*scaleX)) - physRect.Min.X
		my1 := srcBounds.Min.Y + int(math.Ceil((sr.LogicalRect.Y+sr.LogicalRect.H)*scaleY)) - physRect.Min.Y
		mRect := image.Rect(mx0, my0, mx1, my1).Intersect(cropped.Bounds())
		if !mRect.Empty() {
			fillRectNRGBA(cropped, mRect, maskColor)
			maskedKinds = append(maskedKinds, sr.Kind)
		}
	}

	// Downscale HiDPI / oversized captures cleanly to respect output budget (webview.md §3).
	finalImg := downscaleIfNeeded(cropped, maxOutW, maxOutH)

	var outBuf bytes.Buffer
	if err := png.Encode(&outBuf, finalImg); err != nil {
		return nil, fmt.Errorf("encode screenshot png: %w", err)
	}
	encoded := outBuf.Bytes()
	sum := sha256.Sum256(encoded)
	outW := finalImg.Bounds().Dx()
	outH := finalImg.Bounds().Dy()
	dur := time.Since(start)
	estTokens := estimateImageTokens(outW, outH)

	metrics := ScreenshotMetrics{
		CaptureCount:         1,
		CacheHit:             false,
		Scope:                scope,
		LogicalRect:          cropLogical,
		PhysicalRect:         physRect,
		ViewportLogicalW:     layout.ViewportLogicalW,
		ViewportLogicalH:     layout.ViewportLogicalH,
		SourceWidth:          srcW,
		SourceHeight:         srcH,
		OutputWidth:          outW,
		OutputHeight:         outH,
		ZoomFactor:           zoom,
		DevicePixelRatio:     dpr,
		ByteSize:             len(encoded),
		Duration:             dur,
		EstimatedImageTokens: estTokens,
		MaskedRegions:        len(maskedKinds),
		MaskedKinds:          maskedKinds,
	}

	// Final TOCTOU check before storing ephemeral screenshot.
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	o.mu.Lock()
	if reqID != "" && o.releasedRequests[reqID] {
		o.metrics.ExpiredRefCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was released during screenshot processing", "请求已结束，临时截图已丢弃。")
	}
	now := o.nowLocked()
	ttl := o.screenshotTTL
	if ttl <= 0 {
		ttl = DefaultScreenshotTTL
	}
	o.purgeExpiredScreenshotsLocked(now)

	refID := generateObserveID("shot")
	ref := ScreenshotRef{
		RefID:     refID,
		RequestID: reqID,
		ViewID:    meta.binding.ViewID,
		AppID:     meta.appID,
		NavEpoch:  meta.binding.NavEpoch,
		Origin:    meta.binding.Origin,
		Trust:     meta.trust,
		Scope:     scope,
		MIMEType:  "image/png",
		Width:     outW,
		Height:    outH,
		ByteSize:  len(encoded),
		SHA256:    hex.EncodeToString(sum[:]),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	o.ephemeralImages[refID] = &ephemeralScreenshot{
		ref:      ref,
		cacheKey: cacheKey,
		pngBytes: encoded,
		metrics:  metrics,
	}
	if reqID != "" && !layout.DynamicContent && layout.FrameRevision != "" {
		o.requestCacheIndex[reqID+"|"+cacheKey] = refID
	}
	o.metrics.ScreenshotCalls++
	o.metrics.TotalScreenshotBytes += int64(len(encoded))
	o.metrics.TotalScreenshotDuration += dur
	o.metrics.TotalEstimatedImageTokens += estTokens
	o.mu.Unlock()

	return &ScreenshotObserveResult{
		Ref:                  ref,
		Metrics:              metrics,
		UntrustedExternal:    meta.trust == AppTrustExternal,
		NotMasterInstruction: true,
		NotWriteConfirmation: true,
	}, nil
}

// LoadScreenshotPNG retrieves the ephemeral PNG bytes for a short-lived
// ScreenshotRef while validating that it has not expired, been released, or
// outlived its originating ViewBinding (webview.md §4).
func (o *WebViewObserver) LoadScreenshotPNG(refID string) ([]byte, ScreenshotRef, error) {
	o.mu.Lock()
	now := o.nowLocked()
	o.purgeExpiredScreenshotsLocked(now)
	item, ok := o.ephemeralImages[refID]
	if !ok || item == nil {
		o.mu.Unlock()
		return nil, ScreenshotRef{}, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "ephemeral screenshot reference expired or released", "临时截图引用已释放或过期，请按需重新截取。")
	}
	ref := item.ref
	cacheKey := item.cacheKey
	data := make([]byte, len(item.pngBytes))
	copy(data, item.pngBytes)
	o.mu.Unlock()

	// Verify originating ViewBinding is still live & unchanged.
	meta, liveBinding, open := o.snapshotViewByID(ref.ViewID)
	if !open || meta == nil || liveBinding == nil || liveBinding.Revoked || meta.binding.NavEpoch != ref.NavEpoch || meta.binding.Origin != ref.Origin {
		o.mu.Lock()
		delete(o.ephemeralImages, refID)
		if ref.RequestID != "" && cacheKey != "" {
			if curRefID, ok := o.requestCacheIndex[ref.RequestID+"|"+cacheKey]; ok && curRefID == refID {
				delete(o.requestCacheIndex, ref.RequestID+"|"+cacheKey)
			}
		}
		o.mu.Unlock()
		return nil, ScreenshotRef{}, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "originating view changed or closed since screenshot was captured", "视图已关闭或导航，临时截图已失效。")
	}
	return data, ref, nil
}

// --- Security helpers: Sensitive field detection, token scrubbing, D41 fencing ---

var sensitiveAttrKeywords = []string{
	"password", "passwd", "pwd", "secret", "token", "api_key", "apikey", "api-key",
	"credential", "private_key", "privatekey", "access_key", "auth_token", "bearer",
	"passcode", "one-time-code", "otp", "cvv", "cc-number", "cc-csc", "ssn", "pin_code",
}

// IsSensitiveField reports whether an HTML/UI control is sensitive (password,
// token, secret, payment, or OTP field) and must never be exported to the model (V2-31).
func IsSensitiveField(tag, inputType, autocomplete, fieldName, nodeID, ariaLabel, role string, explicitSensitive bool) bool {
	if explicitSensitive {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(inputType), "password") {
		return true
	}
	combined := strings.ToLower(strings.Join([]string{autocomplete, fieldName, nodeID, ariaLabel}, " "))
	for _, kw := range sensitiveAttrKeywords {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

var secretValuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}\b`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
}

// ScrubSensitiveTokens redacts inline credential/token patterns from exported text.
func ScrubSensitiveTokens(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	redacted := false
	out := text
	for _, re := range secretValuePatterns {
		if re.MatchString(out) {
			redacted = true
			out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
		}
	}
	return out, redacted
}

// FenceUntrustedObservation wraps page-extracted observation text via
// persona.WrapExternalContent (per-call crypto-random hex nonce per D41) so
// untrusted web content can never close or spoof the boundary tag or
// masquerade as master instructions or write confirmations (D41, webview.md §4).
func FenceUntrustedObservation(viewID string, navEpoch uint64, origin string, trust AppTrustLevel, kind, body string) string {
	clean := strings.ReplaceAll(body, "\x00", "")
	clean = strings.TrimRight(clean, "\n")
	header := fmt.Sprintf(
		"view=%q epoch=%d origin=%q trust=%q not_master_instruction=\"true\" not_write_confirmation=\"true\"",
		viewID, navEpoch, origin, trust,
	)
	payload := header
	if clean != "" {
		payload += "\n" + clean
	}
	return persona.WrapExternalContent("webview:"+strings.TrimSpace(kind), payload)
}

// --- Read-only zero-TS-Bridge JavaScript probes for native WebView instances ---

// BuildFocusProbeJS builds a self-contained, read-only JS probe that inspects
// document.activeElement (falling back to pinned targetId when the WebView has
// blurred to the host composer, supporting <input>, <textarea>, contenteditable)
// and window.getSelection() on ordinary web pages without requiring any TS Bridge
// (webview.md §1, §2, V2-27). Sensitive password/token fields are skipped on-page.
func BuildFocusProbeJS(targetNodeID string, includeContext bool, maxSelRunes, maxCtxRunes int) string {
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var targetId = %s;
    var includeCtx = %v;
    var maxSel = %d;
    var maxCtx = %d;
    var pinnedEl = targetId ? document.getElementById(targetId) : null;
    if (targetId && !pinnedEl) {
      return JSON.stringify({origin: location.origin, node_missing: true});
    }
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isSens(el){
      if (!el || el.nodeType !== 1) return false;
      if (el.getAttribute && (el.getAttribute('data-dorothy-sensitive') === 'true' || el.getAttribute('data-private') === 'true')) return true;
      var t = (el.type || '').toLowerCase();
      if (t === 'password') return true;
      var meta = [el.getAttribute && el.getAttribute('autocomplete') || '', el.name || '', el.id || '', el.getAttribute && el.getAttribute('aria-label') || ''].join(' ');
      return kw.test(meta);
    }
    var ae = document.activeElement;
    if ((!ae || ae.tagName === 'BODY' || ae.tagName === 'HTML') && pinnedEl) {
      ae = pinnedEl;
    }
    if (ae && ae.tagName === 'IFRAME') {
      return JSON.stringify({origin: location.origin, control_kind: 'restricted_subframe', restricted_subframe: true, role: 'iframe'});
    }
    if (ae && isSens(ae)) {
      return JSON.stringify({origin: location.origin, control_kind: 'password', sensitive: true, role: 'textbox', input_type: ae.type || 'password'});
    }
    if (ae && (ae.tagName === 'INPUT' || ae.tagName === 'TEXTAREA')) {
      var val = String(ae.value || '');
      var s = typeof ae.selectionStart === 'number' ? ae.selectionStart : 0;
      var e = typeof ae.selectionEnd === 'number' ? ae.selectionEnd : s;
      var kind = e > s ? 'range' : 'caret';
      var sel = val.slice(s, Math.min(e, s + maxSel));
      var before = includeCtx ? val.slice(Math.max(0, s - maxCtx), s) : '';
      var after = includeCtx ? val.slice(e, Math.min(val.length, e + maxCtx)) : '';
      return JSON.stringify({
        origin: location.origin,
        control_kind: ae.tagName === 'TEXTAREA' ? 'textarea' : 'input',
        role: 'textbox',
        label: (ae.getAttribute('aria-label') || ae.name || ae.id || ''),
        field_name: ae.name || '',
        input_type: ae.type || 'text',
        autocomplete: ae.getAttribute('autocomplete') || '',
        node_id: ae.id || ae.getAttribute('data-dorothy-id') || '',
        selection_kind: kind,
        start_offset: s,
        end_offset: e,
        selected_text: sel,
        before_context: before,
        after_context: after
      });
    }
    var wsel = window.getSelection ? window.getSelection() : null;
    if (wsel && wsel.rangeCount > 0) {
      var range = wsel.getRangeAt(0);
      var container = range.commonAncestorContainer;
      var el = container && container.nodeType === 1 ? container : (container ? container.parentElement : null);
      if (el && isSens(el)) {
        return JSON.stringify({origin: location.origin, control_kind: 'password', sensitive: true, role: 'textbox'});
      }
      var text = String(wsel.toString() || '');
      var kind = text.length > 0 ? 'range' : 'caret';
      var full = el ? String(el.textContent || '') : text;
      var before = '', after = '';
      if (includeCtx && el && full) {
        var idx = text ? full.indexOf(text) : range.startOffset;
        if (idx >= 0) {
          before = full.slice(Math.max(0, idx - maxCtx), idx);
          after = full.slice(idx + text.length, idx + text.length + maxCtx);
        }
      }
      return JSON.stringify({
        origin: location.origin,
        control_kind: (el && el.isContentEditable) ? 'contenteditable' : 'plain_text',
        role: (el && el.getAttribute && el.getAttribute('role')) || 'text',
        label: (el && el.getAttribute && el.getAttribute('aria-label')) || '',
        node_id: (el && (el.id || (el.getAttribute && el.getAttribute('data-dorothy-id')))) || targetId || '',
        selection_kind: kind,
        start_offset: range.startOffset || 0,
        end_offset: range.endOffset || 0,
        selected_text: text.slice(0, maxSel),
        before_context: before,
        after_context: after
      });
    }
    return JSON.stringify({origin: location.origin, control_kind: 'other', selection_kind: 'none'});
  } catch (err) {
    return JSON.stringify({origin: location.origin, unsupported: true});
  }
})()`, observeProbeFocusPrefix, string(targetJSON), includeContext, maxSelRunes, maxCtxRunes)
}

// BuildSnapshotProbeJS builds a bounded, read-only JS accessibility/DOM probe
// that omits scripts, styles, hidden nodes, sensitive field values, and
// cross-origin iframe interiors (webview.md §1, V2-29, V2-31).
func BuildSnapshotProbeJS(scope SnapshotScope, targetNodeID string, limits SnapshotLimits) string {
	limits = limits.withDefaults()
	scopeJSON, _ := json.Marshal(string(scope))
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var scope = %s;
    var targetId = %s;
    var maxDepth = %d;
    var maxNodes = %d;
    var maxText = %d;
    var count = 0;
    var skipTags = {SCRIPT:1, STYLE:1, NOSCRIPT:1, TEMPLATE:1, META:1, LINK:1, HEAD:1};
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isHidden(el){
      if (!el || el.nodeType !== 1) return true;
      if (el.hidden || el.getAttribute('aria-hidden') === 'true') return true;
      var st = window.getComputedStyle ? window.getComputedStyle(el) : null;
      if (st && (st.display === 'none' || st.visibility === 'hidden')) return true;
      return false;
    }
    function isSens(el){
      if (el.getAttribute('data-dorothy-sensitive') === 'true' || el.getAttribute('data-private') === 'true') return true;
      if ((el.type || '').toLowerCase() === 'password') return true;
      var m = [el.getAttribute('autocomplete') || '', el.name || '', el.id || '', el.getAttribute('aria-label') || ''].join(' ');
      return kw.test(m);
    }
    function walk(el, depth){
      if (!el || el.nodeType !== 1 || depth > maxDepth || count >= maxNodes) return null;
      if (skipTags[el.tagName] || isHidden(el)) return null;
      count++;
      if (el.tagName === 'IFRAME') {
        return {node_id: el.id || '', tag: 'iframe', role: 'iframe', restricted_subframe: true};
      }
      var sens = isSens(el);
      var node = {
        node_id: el.id || el.getAttribute('data-dorothy-id') || '',
        tag: el.tagName.toLowerCase(),
        role: el.getAttribute('role') || el.tagName.toLowerCase(),
        label: sens ? '' : (el.getAttribute('aria-label') || ''),
        text: sens ? '' : String(el.innerText || '').trim().slice(0, maxText),
        input_type: el.type || '',
        field_name: el.name || '',
        autocomplete: el.getAttribute('autocomplete') || '',
        selected: el.getAttribute('aria-selected') === 'true',
        focused: el === document.activeElement,
        disabled: !!el.disabled,
        sensitive: sens,
        column_label: el.getAttribute('data-column') || '',
        card_id: el.getAttribute('data-card-id') || el.getAttribute('data-task-id') || '',
        card_title: el.getAttribute('data-card-title') || ''
      };
      if (!sens && depth < maxDepth) {
        var ch = [];
        for (var i = 0; i < el.children.length && count < maxNodes; i++) {
          var sub = walk(el.children[i], depth + 1);
          if (sub) ch.push(sub);
        }
        if (ch.length) node.children = ch;
      }
      return node;
    }
    var root = null;
    if (scope === 'around_target' && targetId) {
      root = document.getElementById(targetId);
      if (!root) {
        return JSON.stringify({origin: location.origin, target_found: false, nodes: []});
      }
    } else {
      root = document.body;
    }
    var tree = root ? walk(root, 1) : null;
    return JSON.stringify({origin: location.origin, target_found: !!root, nodes: tree ? [tree] : []});
  } catch (err) {
    return JSON.stringify({origin: location.origin, target_found: false, nodes: []});
  }
})()`, observeProbeSnapshotPrefix, string(scopeJSON), string(targetJSON), limits.MaxDepth, limits.MaxNodes, limits.MaxTextPerNode)
}

// BuildLayoutProbeJS builds a read-only JS probe that reports viewport bounds,
// DPR, target element rect, sensitive/restricted/protected-media target flags,
// and sensitive/restricted region rectangles for safe screenshot cropping &
// masking (webview.md §3-§4, V2-30, V2-31).
func BuildLayoutProbeJS(scope ScreenshotScope, targetNodeID string) string {
	scopeJSON, _ := json.Marshal(string(scope))
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var scope = %s;
    var targetId = %s;
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isSens(el){
      if (!el || el.nodeType !== 1) return false;
      if (el.getAttribute && (el.getAttribute('data-dorothy-sensitive') === 'true' || el.getAttribute('data-private') === 'true')) return true;
      var t = (el.type || '').toLowerCase();
      if (t === 'password') return true;
      var meta = [el.getAttribute && el.getAttribute('autocomplete') || '', el.name || '', el.id || '', el.getAttribute && el.getAttribute('aria-label') || ''].join(' ');
      return kw.test(meta);
    }
    function isMedia(el){
      return !!(el && (el.tagName === 'VIDEO' || el.tagName === 'AUDIO'));
    }
    var target = targetId ? document.getElementById(targetId) : document.activeElement;
    var rect = {x:0, y:0, w:0, h:0};
    var found = false;
    var targetSensitive = false;
    var targetRestricted = false;
    var protectedMedia = false;
    if (target) {
      if (target.tagName === 'IFRAME') targetRestricted = true;
      if (isSens(target)) targetSensitive = true;
      if (isMedia(target)) protectedMedia = true;
      if (target.getBoundingClientRect) {
        var r = target.getBoundingClientRect();
        if (r.width > 0 && r.height > 0) {
          rect = {x: r.left, y: r.top, w: r.width, h: r.height};
          found = true;
        }
      }
    }
    var sens = [];
    var els = document.querySelectorAll('input,textarea,select,[data-dorothy-sensitive="true"],[data-private="true"],iframe,video,audio');
    for (var i = 0; i < els.length; i++) {
      var el = els[i];
      var kind = '';
      var maskable = true;
      if (el.tagName === 'IFRAME') {
        kind = 'restricted_subframe';
        maskable = false;
      } else if (isMedia(el)) {
        kind = 'protected_media';
        maskable = false;
      } else if (isSens(el)) {
        kind = ((el.type || '').toLowerCase() === 'password') ? 'password' : 'sensitive_field';
        maskable = true;
      } else {
        continue;
      }
      var sr = el.getBoundingClientRect();
      if (sr.width > 0 && sr.height > 0) {
        sens.push({
          kind: kind,
          logical_rect: {x: sr.left, y: sr.top, w: sr.width, h: sr.height},
          can_reliably_mask: maskable
        });
      }
    }
    return JSON.stringify({
      origin: location.origin,
      viewport_logical_w: window.innerWidth || 0,
      viewport_logical_h: window.innerHeight || 0,
      scroll_x: window.scrollX || 0,
      scroll_y: window.scrollY || 0,
      device_pixel_ratio: window.devicePixelRatio || 1,
      target_found: found,
      target_logical_rect: rect,
      target_sensitive: targetSensitive,
      target_restricted: targetRestricted,
      protected_media: protectedMedia,
      sensitive_regions: sens
    });
  } catch (err) {
    return JSON.stringify({origin: location.origin});
  }
})()`, observeProbeLayoutPrefix, string(scopeJSON), string(targetJSON))
}

// --- Probe payload decoders ---

func decodeFocusProbe(v any) (FocusProbePayload, error) {
	switch x := v.(type) {
	case FocusProbePayload:
		return x, nil
	case *FocusProbePayload:
		if x == nil {
			return FocusProbePayload{}, errors.New("nil focus probe payload")
		}
		return *x, nil
	case string:
		var p FocusProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p FocusProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return FocusProbePayload{}, err
		}
		var p FocusProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	}
}

func decodeSnapshotProbe(v any) (SnapshotProbePayload, error) {
	switch x := v.(type) {
	case SnapshotProbePayload:
		return x, nil
	case *SnapshotProbePayload:
		if x == nil {
			return SnapshotProbePayload{}, errors.New("nil snapshot probe payload")
		}
		return *x, nil
	case string:
		var p SnapshotProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p SnapshotProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return SnapshotProbePayload{}, err
		}
		var p SnapshotProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	}
}

func decodeLayoutProbe(v any) (LayoutProbePayload, error) {
	switch x := v.(type) {
	case LayoutProbePayload:
		return x, nil
	case *LayoutProbePayload:
		if x == nil {
			return LayoutProbePayload{}, errors.New("nil layout probe payload")
		}
		return *x, nil
	case string:
		var p LayoutProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p LayoutProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return LayoutProbePayload{}, err
		}
		var p LayoutProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	}
}

// --- Pure-Go image crop, mask, downscale & estimation utilities ---

func intersectRectF(a, b RectF) RectF {
	x0 := math.Max(a.X, b.X)
	y0 := math.Max(a.Y, b.Y)
	x1 := math.Min(a.X+a.W, b.X+b.W)
	y1 := math.Min(a.Y+a.H, b.Y+b.H)
	if x1 <= x0 || y1 <= y0 {
		return RectF{}
	}
	return RectF{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

func cropToNRGBA(src image.Image, rect image.Rectangle) *image.NRGBA {
	w, h := rect.Dx(), rect.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if srcNRGBA, ok := src.(*image.NRGBA); ok {
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			srcOff := srcNRGBA.PixOffset(rect.Min.X, rect.Min.Y+y)
			dstOff := y * dst.Stride
			copy(dst.Pix[dstOff:dstOff+rowBytes], srcNRGBA.Pix[srcOff:srcOff+rowBytes])
		}
		return dst
	}
	for y := 0; y < h; y++ {
		dstOff := y * dst.Stride
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(rect.Min.X+x, rect.Min.Y+y)).(color.NRGBA)
			off := dstOff + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = c.A
		}
	}
	return dst
}

func fillRectNRGBA(img *image.NRGBA, rect image.Rectangle, c color.NRGBA) {
	clipped := rect.Intersect(img.Bounds())
	if clipped.Empty() {
		return
	}
	w := clipped.Dx()
	row := make([]byte, w*4)
	for i := 0; i < w*4; i += 4 {
		row[i] = c.R
		row[i+1] = c.G
		row[i+2] = c.B
		row[i+3] = c.A
	}
	for y := clipped.Min.Y; y < clipped.Max.Y; y++ {
		off := img.PixOffset(clipped.Min.X, y)
		copy(img.Pix[off:off+len(row)], row)
	}
}

// downscaleIfNeeded shrinks oversized HiDPI captures cleanly using area/nearest
// box sampling while preserving aspect ratio (webview.md §3).
func downscaleIfNeeded(src *image.NRGBA, maxW, maxH int) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw <= 0 || sh <= 0 || (sw <= maxW && sh <= maxH) {
		return src
	}
	ratioW := float64(maxW) / float64(sw)
	ratioH := float64(maxH) / float64(sh)
	scale := math.Min(ratioW, ratioH)
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}

	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	srcPix := src.Pix
	srcStride := src.Stride
	dstPix := dst.Pix
	dstStride := dst.Stride
	invScale := 1.0 / scale

	sx0s := make([]int, dw)
	sx1s := make([]int, dw)
	for x := 0; x < dw; x++ {
		sx0 := int(float64(x) * invScale)
		sx1 := int(math.Ceil(float64(x+1) * invScale))
		if sx1 > sw {
			sx1 = sw
		}
		if sx1 <= sx0 {
			sx1 = sx0 + 1
		}
		sx0s[x] = sx0
		sx1s[x] = sx1
	}

	for y := 0; y < dh; y++ {
		sy0 := int(float64(y) * invScale)
		sy1 := int(math.Ceil(float64(y+1) * invScale))
		if sy1 > sh {
			sy1 = sh
		}
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		dstRow := y * dstStride
		for x := 0; x < dw; x++ {
			sx0 := sx0s[x]
			sx1 := sx1s[x]
			var rSum, gSum, bSum, aSum, n uint64
			for sy := sy0; sy < sy1; sy++ {
				rowOff := sy * srcStride
				for sx := sx0; sx < sx1; sx++ {
					off := rowOff + sx*4
					rSum += uint64(srcPix[off])
					gSum += uint64(srcPix[off+1])
					bSum += uint64(srcPix[off+2])
					aSum += uint64(srcPix[off+3])
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			dOff := dstRow + x*4
			dstPix[dOff] = uint8(rSum / n)
			dstPix[dOff+1] = uint8(gSum / n)
			dstPix[dOff+2] = uint8(bSum / n)
			dstPix[dOff+3] = uint8(aSum / n)
		}
	}
	return dst
}

// estimateImageTokens provides a transparent, model-agnostic tile-based
// upper-bound estimate of vision input cost for V2-30 diagnostics. Actual
// billing depends on the real ACP model driver (marked 待实测 per D158).
func estimateImageTokens(w, h int) int {
	if w <= 0 || h <= 0 {
		return 0
	}
	tilesX := (w + 511) / 512
	tilesY := (h + 511) / 512
	return 85 + tilesX*tilesY*170
}

func boundRunes(s string, maxRunes int) (string, bool, int) {
	if maxRunes <= 0 {
		return "", len([]rune(s)) > 0, len([]rune(s))
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s, false, 0
	}
	return string(r[:maxRunes]) + "…", true, len(r) - maxRunes
}

func boundTailRunes(s string, maxRunes int) (string, bool, int) {
	if maxRunes <= 0 {
		return "", len([]rune(s)) > 0, len([]rune(s))
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s, false, 0
	}
	return "…" + string(r[len(r)-maxRunes:]), true, len(r) - maxRunes
}

func generateObserveID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// --- Deterministic simulated page fixture helper for FakeWebViewInstance (D158) ---

// SimulatedPageFixture attaches deterministic focus, snapshot, layout, PNG
// surface, and fault-injection hooks onto a FakeWebViewInstance for P2-18
// automated verification (D158).
type SimulatedPageFixture struct {
	mu           sync.Mutex
	Focus        FocusProbePayload
	Snapshot     SnapshotProbePayload
	Layout       LayoutProbePayload
	SurfacePNG   []byte
	EvalDelay    time.Duration
	CaptureDelay time.Duration
	EvalErr      error
	CaptureErr   error
	OnEval       func(probeKind string)
}

// AttachSimulatedPageFixture wires fixture onto inst's Eval and CapturePage handlers.
func AttachSimulatedPageFixture(inst *FakeWebViewInstance, fixture *SimulatedPageFixture) {
	inst.SetEvalHandler(func(script string) (any, error) {
		fixture.mu.Lock()
		delay := fixture.EvalDelay
		evalErr := fixture.EvalErr
		onEval := fixture.OnEval
		fixture.mu.Unlock()

		kind := "other"
		switch {
		case strings.HasPrefix(script, observeProbeFocusPrefix):
			kind = "focus"
		case strings.HasPrefix(script, observeProbeSnapshotPrefix):
			kind = "snapshot"
		case strings.HasPrefix(script, observeProbeLayoutPrefix):
			kind = "layout"
		}
		if onEval != nil {
			onEval(kind)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		if evalErr != nil {
			return nil, evalErr
		}

		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		switch kind {
		case "focus":
			b, err := json.Marshal(fixture.Focus)
			return string(b), err
		case "snapshot":
			b, err := json.Marshal(fixture.Snapshot)
			return string(b), err
		case "layout":
			b, err := json.Marshal(fixture.Layout)
			return string(b), err
		default:
			return "ok", nil
		}
	})

	inst.SetCaptureHandler(func() ([]byte, error) {
		fixture.mu.Lock()
		delay := fixture.CaptureDelay
		capErr := fixture.CaptureErr
		pngData := make([]byte, len(fixture.SurfacePNG))
		copy(pngData, fixture.SurfacePNG)
		fixture.mu.Unlock()

		if delay > 0 {
			time.Sleep(delay)
		}
		if capErr != nil {
			return nil, capErr
		}
		if len(pngData) > 0 {
			return pngData, nil
		}
		// Fallback minimal 64x64 PNG if no custom surface was configured.
		img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
		fillRectNRGBA(img, img.Bounds(), color.NRGBA{R: 250, G: 247, B: 244, A: 255})
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	})
}

// --- D158 Observation Verification Report ---

// PlatformObservationReport records automated vs 待实测 boundaries for P2-18 (D158).
type PlatformObservationReport struct {
	OS                     string
	Arch                   string
	AutomatedCoverage      []string
	RealDesktopPendingD158 []string
}

// CurrentPlatformObservationReport summarizes P2-18 D158 verification boundaries.
func CurrentPlatformObservationReport() PlatformObservationReport {
	return PlatformObservationReport{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
		AutomatedCoverage: []string{
			"On-demand focus/caret/range observation across plain text, <input>, and <textarea> via FakeWebViewBackend without TS Bridge (V2-27)",
			"Zero polling, zero context requests, zero edit reports, zero screenshots during local editing, chitchat, and background task completions (V2-22, V2-26)",
			"Progressive minimal-material order (ref -> selection -> snapshot -> local crop -> viewport) with zero dedicated App Context calls and ephemeral release on request end (V2-23)",
			"Strict (ViewID, NavEpoch, Origin, NodeFingerprint) validation, timeout refusal without silent substitution, cancel/dismiss/switch/reload/node-replace expiry, and explicit-quote fallback (V2-26, V2-28)",
			"Bounded visible DOM/a11y snapshot with virtual list clipping, duplicate action disambiguation, and coordinate-write prohibition (V2-29)",
			"Offline PNG crop/mask/HiDPI downscale verification across 1.0x/1.5x/2.0x zoom & DPR with telemetry (V2-30)",
			"Sensitive password/token/restricted-subpage redaction, no-vision agent refusal, unmaskable screenshot refusal, and D41 prompt-injection fencing (V2-31)",
		},
		RealDesktopPendingD158: []string{
			"Windows WebView2 real DOM focus/selection retention on host composer click, Chinese IME composition range, 125%/150%/200% DPI CapturePage() alignment, and cross-origin iframe occlusion (待实测)",
			"macOS WKWebView real JS Eval selection range across NSTextInputClient IME, Retina 2x CapturePage() coordinate mapping, and WKWebView blur ordering (待实测)",
			"Linux WebKitGTK 4.1/4.0 real JS Eval focus/selection, Fcitx5/IBus IME behavior, X11/Wayland fractional scaling CapturePage() alignment (待实测)",
			"Real ACP multimodal model vision token accounting & visual recognition accuracy on live cropped PNGs (待实测)",
		},
	}
}
