package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
)

const (
	// Built-in P2-15 system WebView App IDs (Issue #17, D86, D105, V2-44).
	SystemAppSettingsID = "system-settings"
	SystemAppMemoryID   = "system-memory"
	SystemAppScheduleID = "system-schedule"
	SystemAppBoardID    = "system-board"

	maxSystemAppAuditEntries = 256
	maxEchoLedgerEntries     = 256
)

// Sentinel errors returned by the built-in system WebView App host gateway.
var (
	ErrSystemAppOnly             = errors.New("system app action requires a trusted built-in system view")
	ErrSystemActionUnavailable   = errors.New("core bridge does not support managed action invocation")
	ErrSystemProtectedSecretOnly = errors.New("secret writes require the protected input channel on settings or native recovery")
	ErrSystemSecretReadForbidden = errors.New("plaintext secrets cannot be read through system app channels, events, or history")
	ErrSystemDraftConflict       = errors.New("stale version conflict: user draft preserved")
)

// UIEventClass classifies UI and Core interactions according to D82 & V2-16 so
// pure local edits, state refreshes, next-turn perception updates, immediate
// control actions, and explicit Agent wakes remain strictly separated.
type UIEventClass string

const (
	EventClassUI         UIEventClass = "ui"         // continuous typing, scroll, focus -> zero Core write, zero wake
	EventClassState      UIEventClass = "state"      // saving doc/config/reminder -> refresh views only, zero wake
	EventClassPerception UIEventClass = "perception" // agreement/memory revision -> next turn / rotation, zero immediate wake
	EventClassControl    UIEventClass = "control"    // task cancel, turn cancel, pause -> immediate control path, never waits for model
	EventClassWake       UIEventClass = "wake"       // explicit master chat send -> enters main queue and wakes Agent
)

// SystemAppSpec describes the static trust and least-privilege capability
// boundary of a built-in Dorothy system WebView App (D86, D102, D105, V2-21, V2-44).
type SystemAppSpec struct {
	AppID                  string
	Title                  string
	Subtitle               string
	Origin                 string
	ProvidesAppContext     bool // Settings App explicitly sets false (V2-21, D88)
	RequiresExternalBridge bool // Always false for system Apps (V2-21)
	RequiresMCPHop         bool // Always false for system Apps (V2-21)
	AllowedCoreActions     []model.ActionName
	ViewActions            map[ViewAction]bool
	GrantedObjects         map[string]bool
}

// BuiltinSystemAppSpecs returns the authoritative least-privilege capability
// definitions for Dorothy's four built-in system WebView Apps:
// Settings, Memory, Schedule (Reminders + Persistent Reflexes), and Board (V2-44).
func BuiltinSystemAppSpecs() []SystemAppSpec {
	return []SystemAppSpec{
		{
			AppID:                  SystemAppSettingsID,
			Title:                  "设置",
			Subtitle:               "系统 App · 配置、底座与模型策略",
			Origin:                 "dorothy-app://system-settings",
			ProvidesAppContext:     false, // V2-21: Settings App provides NO App Context
			RequiresExternalBridge: false,
			RequiresMCPHop:         false,
			AllowedCoreActions: []model.ActionName{
				model.ActionStatusGet,
				model.ActionAgentList,
				model.ActionConfigList,
				model.ActionConfigDescribe,
				model.ActionConfigGet,
				model.ActionConfigSet,
				model.ActionConfigReset,
				model.ActionConfigHistory,
				model.ActionConfigRollback,
				model.ActionHarnessList,
				model.ActionHarnessStatus,
				model.ActionHarnessProbe,
				model.ActionHarnessPolicyGet,
				model.ActionHarnessPolicySet,
				model.ActionModelPolicySet,
				model.ActionSegmentRotate,
			},
			ViewActions: map[ViewAction]bool{
				ViewActionReadSnapshot:       true,
				ViewActionRefresh:            true,
				ViewActionSelectObject:       true,
				ViewActionProposeConfigPatch: true,
			},
			GrantedObjects: map[string]bool{
				"settings:appearance": true,
				"settings:persona":    true,
				"settings:harness":    true,
				"settings:policy":     true,
				"settings:secrets":    true,
				"settings:history":    true,
			},
		},
		{
			AppID:                  SystemAppMemoryID,
			Title:                  "记忆",
			Subtitle:               "系统 App · 约定出处、认知版本与段历史",
			Origin:                 "dorothy-app://system-memory",
			ProvidesAppContext:     false,
			RequiresExternalBridge: false,
			RequiresMCPHop:         false,
			AllowedCoreActions: []model.ActionName{
				model.ActionStatusGet,
				model.ActionAgreementList,
				model.ActionAgreementAdd,
				model.ActionAgreementRemove,
				model.ActionCognitionList,
				model.ActionCognitionHistory,
				model.ActionCognitionAdd,
				model.ActionCognitionUpdate,
				model.ActionCognitionRemove,
				model.ActionHistoryRecent,
				model.ActionHistorySearch,
				model.ActionHistoryGet,
				model.ActionSegmentList,
				model.ActionSegmentTree,
				model.ActionSegmentRead,
				model.ActionDreamTrigger,
			},
			ViewActions: map[ViewAction]bool{
				ViewActionReadSnapshot: true,
				ViewActionRefresh:      true,
				ViewActionSelectObject: true,
				ViewActionAttachDraft:  true,
			},
			GrantedObjects: map[string]bool{
				"memory:agreements": true,
				"memory:cognitions": true,
				"memory:segments":   true,
			},
		},
		{
			AppID:                  SystemAppScheduleID,
			Title:                  "日程",
			Subtitle:               "系统 App · 提醒与持久反射规则",
			Origin:                 "dorothy-app://system-schedule",
			ProvidesAppContext:     false,
			RequiresExternalBridge: false,
			RequiresMCPHop:         false,
			AllowedCoreActions: []model.ActionName{
				model.ActionStatusGet,
				model.ActionReminderList,
				model.ActionReminderAdd,
				model.ActionReminderPause,
				model.ActionReminderResume,
				model.ActionReminderDelete,
				model.ActionReminderTriggers,
				model.ActionReminderAck,
				model.ActionReflexList,
				model.ActionReflexTestRun,
				model.ActionReflexEnable,
				model.ActionReflexUpdate,
				model.ActionReflexPause,
				model.ActionReflexResume,
				model.ActionReflexRollback,
				model.ActionReflexRevoke,
				model.ActionReflexRuns,
				model.ActionReflexCandidateList,
				model.ActionViewReflexDiscover,
			},
			ViewActions: map[ViewAction]bool{
				ViewActionReadSnapshot: true,
				ViewActionRefresh:      true,
				ViewActionSelectObject: true,
				ViewActionAttachDraft:  true,
			},
			GrantedObjects: map[string]bool{
				"schedule:reminders": true,
				"schedule:reflexes":  true,
				"schedule:triggers":  true,
			},
		},
		{
			AppID:                  SystemAppBoardID,
			Title:                  "看板",
			Subtitle:               "系统 App · 受管任务与状态",
			Origin:                 "dorothy-app://system-board",
			ProvidesAppContext:     true, // Board may optionally expose selected task reference (apps.md §1)
			RequiresExternalBridge: false,
			RequiresMCPHop:         false,
			AllowedCoreActions: []model.ActionName{
				model.ActionStatusGet,
				model.ActionTaskList,
				model.ActionTaskGet,
				model.ActionTaskAttempts,
				model.ActionTaskCreate,
				model.ActionTaskUpdate,
				model.ActionTaskReport,
				model.ActionTaskComplete,
				model.ActionTaskCancel,
				model.ActionTaskRetry,
				model.ActionTaskTakeover,
				model.ActionTaskVerify,
				model.ActionWorkspaceList,
				model.ActionBranchList,
				model.ActionSegmentList,
				model.ActionSegmentRead,
				model.ActionSegmentSteer,
				model.ActionSegmentPause,
				model.ActionSegmentResume,
			},
			ViewActions: map[ViewAction]bool{
				ViewActionReadSnapshot: true,
				ViewActionRefresh:      true,
				ViewActionSelectObject: true,
				ViewActionAttachDraft:  true,
			},
			GrantedObjects: map[string]bool{
				"board:tasks": true,
			},
		},
	}
}

// BuiltinSystemApps converts BuiltinSystemAppSpecs into SidebarManager catalog descriptors.
func BuiltinSystemApps() []SideAppDescriptor {
	specs := BuiltinSystemAppSpecs()
	out := make([]SideAppDescriptor, 0, len(specs))
	for _, sp := range specs {
		out = append(out, SideAppDescriptor{
			AppID:          sp.AppID,
			Title:          sp.Title,
			Subtitle:       sp.Subtitle,
			Trust:          AppTrustSystem,
			Origin:         sp.Origin,
			AllowedActions: cloneViewActionMap(sp.ViewActions),
			GrantedObjects: cloneStringBoolMap(sp.GrantedObjects),
		})
	}
	return out
}

// LookupSystemAppSpec looks up a built-in system App specification by AppID.
func LookupSystemAppSpec(appID string) (SystemAppSpec, bool) {
	id := strings.TrimSpace(appID)
	for _, sp := range BuiltinSystemAppSpecs() {
		if sp.AppID == id {
			return sp, true
		}
	}
	return SystemAppSpec{}, false
}

// IsBuiltinSystemAppID reports whether appID belongs to a built-in Dorothy
// system App (P2-15 production system Apps or P2-14 system sample Apps).
func IsBuiltinSystemAppID(appID string) bool {
	if _, ok := LookupSystemAppSpec(appID); ok {
		return true
	}
	for _, b := range BuiltinSampleApps() {
		if b.AppID == appID && b.Trust == AppTrustSystem {
			return true
		}
	}
	return false
}

func cloneViewActionMap(in map[ViewAction]bool) map[ViewAction]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[ViewAction]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneStringBoolMap(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ClassifyActionEvent classifies a managed dorothy action into D82's event classes
// so tests and the UI shell verify immediate control vs next-turn vs refresh-only (V2-16).
func ClassifyActionEvent(action model.ActionName) UIEventClass {
	switch action {
	case model.ActionTaskCancel,
		model.ActionSegmentCancel,
		model.ActionSegmentPause,
		model.ActionReminderPause,
		model.ActionReminderDelete,
		model.ActionReflexPause,
		model.ActionReflexRevoke,
		model.ActionMessageWithdraw:
		return EventClassControl
	case model.ActionAgreementAdd,
		model.ActionAgreementRemove,
		model.ActionCognitionAdd,
		model.ActionCognitionUpdate,
		model.ActionCognitionRemove:
		return EventClassPerception
	default:
		return EventClassState
	}
}

// ClassifyCoreEvent classifies an incoming Core event for UI refresh/echo handling (D82, V2-16).
func ClassifyCoreEvent(ev model.Event) UIEventClass {
	switch ev.Kind {
	case model.EventMemoryChanged:
		return EventClassPerception
	case model.EventTaskChanged:
		if ev.Task != nil && ev.Task.Status == "cancelled" {
			return EventClassControl
		}
		return EventClassState
	case model.EventMessageAdded:
		if ev.Message != nil && ev.Message.Speaker == model.SpeakerMaster {
			return EventClassWake
		}
		return EventClassState
	case model.EventConfigChanged,
		model.EventReminderChanged,
		model.EventReminderNotification,
		model.EventReflexRuleChanged,
		model.EventReflexNotification,
		model.EventStatusChanged,
		model.EventAgentsUpdated,
		model.EventBranchHeadChanged,
		model.EventWorkspaceChanged,
		model.EventSegmentChanged,
		model.EventSnapshot:
		return EventClassState
	default:
		return EventClassUI
	}
}

// SystemAppActionRequest is an authenticated request from an open built-in
// system WebView App to invoke a least-privilege internal Core managed action.
type SystemAppActionRequest struct {
	ViewID          string           `json:"view_id"`
	NavEpoch        uint64           `json:"nav_epoch"`
	Origin          string           `json:"origin"`
	ChannelToken    string           `json:"channel_token"`
	RequestID       string           `json:"request_id,omitempty"`
	ClientID        string           `json:"client_id,omitempty"`
	Action          model.ActionName `json:"action"`
	TargetID        string           `json:"target_id,omitempty"`
	Workspace       string           `json:"workspace,omitempty"`
	ExpectedVersion *int64           `json:"expected_version,omitempty"`
	Params          any              `json:"params,omitempty"`
	UserDraft       string           `json:"user_draft,omitempty"` // preserved locally if Core returns 409 version_conflict
}

// DraftConflict captures an optimistic version conflict so the system App can
// show the latest server state while strictly preserving the user's unsaved draft (Issue #17, V2-09).
type DraftConflict struct {
	AppID           string    `json:"app_id"`
	ObjectID        string    `json:"object_id"`
	Action          string    `json:"action"`
	ExpectedVersion int64     `json:"expected_version,omitempty"`
	CurrentVersion  int64     `json:"current_version,omitempty"`
	UserDraft       string    `json:"user_draft"`
	Reason          string    `json:"reason"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// SystemAppActionResult reports the domain-verified outcome of a system App action.
type SystemAppActionResult struct {
	Allowed            bool             `json:"allowed"`
	AppID              string           `json:"app_id"`
	ViewID             string           `json:"view_id"`
	Action             model.ActionName `json:"action"`
	Source             string           `json:"source"`
	Changed            bool             `json:"changed"`
	Replayed           bool             `json:"replayed,omitempty"`
	Effective          string           `json:"effective,omitempty"`
	EventClass         UIEventClass     `json:"event_class"`
	WokeAgent          bool             `json:"woke_agent"`
	UsedExternalBridge bool             `json:"used_external_bridge"`
	UsedMCPHop         bool             `json:"used_mcp_hop"`
	UsedAppContext     bool             `json:"used_app_context"`
	Data               any              `json:"data,omitempty"`
	Conflict           *DraftConflict   `json:"conflict,omitempty"`
}

// SystemAppSecretRequest submits a credential strictly via the protected input
// channel of the built-in Settings App or native recovery entry (V2-43).
type SystemAppSecretRequest struct {
	ViewID       string
	NavEpoch     uint64
	Origin       string
	ChannelToken string
	ViaRecovery  bool // true only when invoked from native recovery entry while WebView is degraded
	Key          string
	Value        string
}

// AgreementProvenanceCheck reports local source verification for a standing agreement (V2-09).
type AgreementProvenanceCheck struct {
	AgreementID   string `json:"agreement_id"`
	SourceMsgID   string `json:"source_msg_id"`
	Verified      bool   `json:"verified"`
	Speaker       string `json:"speaker,omitempty"`
	OriginalText  string `json:"original_text,omitempty"`
	SegmentID     string `json:"segment_id,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
}

// SystemAppEventOutcome summarizes how an incoming Core event was handled by the
// system App host (echo deduplication vs live view refresh, zero double-write / wake).
type SystemAppEventOutcome struct {
	Kind           model.EventKind `json:"kind"`
	EventClass     UIEventClass    `json:"event_class"`
	EchoSkipped    bool            `json:"echo_skipped"`
	ViewsRefreshed []string        `json:"views_refreshed,omitempty"`
	DraftPreserved bool            `json:"draft_preserved,omitempty"`
	WokeAgent      bool            `json:"woke_agent"`
	TriggeredWrite bool            `json:"triggered_write"`
}

// SystemAppAuditEntry records sanitized system-App host decisions without ever
// storing ChannelTokens or secret values.
type SystemAppAuditEntry struct {
	Timestamp time.Time        `json:"timestamp"`
	AppID     string           `json:"app_id,omitempty"`
	ViewID    string           `json:"view_id,omitempty"`
	NavEpoch  uint64           `json:"nav_epoch,omitempty"`
	Origin    string           `json:"origin,omitempty"`
	Action    model.ActionName `json:"action"`
	TargetID  string           `json:"target_id,omitempty"`
	Source    string           `json:"source,omitempty"`
	Allowed   bool             `json:"allowed"`
	Reason    string           `json:"reason"`
}

// SystemAppMetrics captures verifiable counters for V2-15, V2-16, V2-21, V2-42, V2-43, V2-44, V2-72.
type SystemAppMetrics struct {
	InternalActionCalls     int `json:"internal_action_calls"`
	ExternalBridgeCalls     int `json:"external_bridge_calls"` // invariant: always 0
	MCPHopCalls             int `json:"mcp_hop_calls"`         // invariant: always 0
	AppContextCalls         int `json:"app_context_calls"`     // invariant: always 0 for Settings App
	AgentWakeCount          int `json:"agent_wake_count"`      // invariant: always 0 for system App ops
	EchoDeduplicatedCount   int `json:"echo_deduplicated_count"`
	ViewRefreshCount        int `json:"view_refresh_count"`
	ControlPathCount        int `json:"control_path_count"`
	PerceptionUpdateCount   int `json:"perception_update_count"`
	LocalUIEditCount        int `json:"local_ui_edit_count"`
	DraftConflictsPreserved int `json:"draft_conflicts_preserved"`
	ProtectedSecretsWritten int `json:"protected_secrets_written"`
	RejectedCalls           int `json:"rejected_calls"`
	RecoveryActionCalls     int `json:"recovery_action_calls"`
}

// SystemViewBootstrap carries the view-scoped capability metadata injected
// into a mounted built-in system App's offline HTML so its interactive forms
// and controls can authenticate back to SystemAppHost.HandleWebViewMessage.
// It NEVER contains IPC endpoints, bearer tokens, or user credentials.
type SystemViewBootstrap struct {
	AppID        string  `json:"app_id"`
	ViewID       string  `json:"view_id"`
	NavEpoch     uint64  `json:"nav_epoch"`
	Origin       string  `json:"origin"`
	ChannelToken string  `json:"channel_token"`
	LocalDraft   string  `json:"local_draft,omitempty"`
	ScrollY      float64 `json:"scroll_y,omitempty"`
}

// SystemWebViewMessage is the controlled JSON message envelope sent from a
// built-in system WebView App's interactive controls to SystemAppHost.
type SystemWebViewMessage struct {
	Kind            string           `json:"kind"` // "action" | "protected_secret" | "local_draft" | "verify_agreement"
	ViewID          string           `json:"view_id"`
	NavEpoch        uint64           `json:"nav_epoch"`
	Origin          string           `json:"origin"`
	ChannelToken    string           `json:"channel_token"`
	RequestID       string           `json:"request_id,omitempty"`
	Action          model.ActionName `json:"action,omitempty"`
	TargetID        string           `json:"target_id,omitempty"`
	Workspace       string           `json:"workspace,omitempty"`
	ExpectedVersion *int64           `json:"expected_version,omitempty"`
	Params          json.RawMessage  `json:"params,omitempty"`
	UserDraft       string           `json:"user_draft,omitempty"`
	ScrollY         *float64         `json:"scroll_y,omitempty"`
	SecretKey       string           `json:"secret_key,omitempty"`
	SecretValue     string           `json:"secret_value,omitempty"`
	SourceMsgID     string           `json:"source_msg_id,omitempty"`
}

// SystemWebViewReply is the sanitized JSON response envelope returned to the
// calling system WebView page after host verification and Core execution.
type SystemWebViewReply struct {
	OK         bool                      `json:"ok"`
	Kind       string                    `json:"kind"`
	Action     model.ActionName          `json:"action,omitempty"`
	Source     string                    `json:"source,omitempty"`
	Changed    bool                      `json:"changed,omitempty"`
	Effective  string                    `json:"effective,omitempty"`
	EventClass UIEventClass              `json:"event_class,omitempty"`
	WokeAgent  bool                      `json:"woke_agent"`
	Error      string                    `json:"error,omitempty"`
	Conflict   *DraftConflict            `json:"conflict,omitempty"`
	Provenance *AgreementProvenanceCheck `json:"provenance,omitempty"`
	Data       any                       `json:"data,omitempty"`
}

// SystemAppProjection bundles sanitized live domain projections used to render
// built-in offline HTML for Settings, Memory, Schedule, and Board system Apps.
type SystemAppProjection struct {
	Base          ViewSnapshotProjection
	ViewBootstrap *SystemViewBootstrap
	ConfigView    *model.ConfigView
	ConfigFields  []model.ConfigFieldSpec
	ConfigHistory []model.ConfigRevision
	Harnesses     []model.HarnessSummaryView
	Agreements    []model.Agreement
	Cognitions    []model.Cognition
	Segments      []model.SegmentNode
	Reminders     []model.Reminder
	Triggers      []model.ReminderTrigger
	ReflexRules   []model.ReflexRule
	ReflexRuns    []model.ReflexRuleRun
	Candidates    []model.ReflexCandidate
	Tasks         []model.ManagedTask
	Conflicts     []DraftConflict
	LastChange    *model.ConfigChangeMeta
	Dream         model.DreamState
}

// MinimalRecoveryStatus is the model-free diagnostic snapshot shown by the
// native recovery entry whenever WebView is unavailable (V2-44, operations.md §4).
type MinimalRecoveryStatus struct {
	WebViewAvailable  bool                     `json:"webview_available"`
	UnavailableReason string                   `json:"unavailable_reason"`
	CoreReachable     bool                     `json:"core_reachable"`
	ModelRequired     bool                     `json:"model_required"` // always false
	ConfigVersion     int64                    `json:"config_version"`
	SavedHarness      model.HarnessKind        `json:"saved_harness"`
	SavedModel        string                   `json:"saved_model,omitempty"`
	ActualHarness     model.HarnessKind        `json:"actual_harness,omitempty"`
	ActualModel       string                   `json:"actual_model,omitempty"`
	WaitingReason     string                   `json:"waiting_reason,omitempty"`
	ActiveReminders   int                      `json:"active_reminders"`
	ActiveReflexes    int                      `json:"active_reflexes"`
	PendingQueue      int                      `json:"pending_queue"`
	RollbackVersions  []int64                  `json:"rollback_versions,omitempty"`
	CLICommands       []string                 `json:"cli_commands"`
	LastError         string                   `json:"last_error,omitempty"`
	SecretsConfigured []model.SecretStatusView `json:"secrets_configured,omitempty"`
	UpdatedAt         time.Time                `json:"updated_at"`
}

type activeViewGrant struct {
	appID    string
	viewID   string
	navEpoch uint64
	identity model.CallerIdentity
	token    string
}

// SystemAppHost coordinates built-in system WebView Apps (Settings, Memory,
// Schedule, Board) on top of SidebarManager and Core's unified ActionBridge.
//
// Architectural invariants:
//   - Strict trust boundary (D86, V2-44): only host-registered AppTrustSystem
//     views with live (ViewID, NavEpoch, Origin, ChannelToken) may call internal
//     system App actions. External pages are rejected before touching Core.
//   - Shared business service path (D81, D102, V2-15, V2-42, V2-72): every write
//     goes through Core's ActionBridge with a per-view scoped CallerAppView grant,
//     sharing validation, persistence, events, and real source attribution.
//   - Zero external Bridge / MCP / App Context overhead for Settings (V2-21).
//   - Echo deduplication (V2-15, V2-42) and draft preservation on version conflict (V2-09).
type SystemAppHost struct {
	mu             sync.Mutex
	sidebar        *SidebarManager
	bridge         CoreBridge
	grants         map[string]*activeViewGrant // keyed by viewID
	conflicts      map[string]DraftConflict    // keyed by appID + ":" + objectID
	seenOps        map[string]struct{}
	seenOpOrder    []string
	lastCfgVer     int64
	lastInstanceID string
	lastSeq        uint64
	metrics        SystemAppMetrics
	auditLog       []SystemAppAuditEntry
	nowFn          func() time.Time
}

// NewSystemAppHost creates a SystemAppHost bound to sidebar and bridge, and
// attaches a lifecycle listener so closing, refreshing, crashing, or changing
// origin of any system view immediately revokes its Core-side scoped grant.
func NewSystemAppHost(sidebar *SidebarManager, bridge CoreBridge) *SystemAppHost {
	if sidebar == nil {
		sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	h := &SystemAppHost{
		sidebar:   sidebar,
		bridge:    bridge,
		grants:    make(map[string]*activeViewGrant),
		conflicts: make(map[string]DraftConflict),
		seenOps:   make(map[string]struct{}),
		nowFn:     time.Now,
	}
	sidebar.AddLifecycleListener(func(event, viewID, appID string, epoch uint64) {
		h.handleViewLifecycle(event, viewID, appID, epoch)
	})
	sidebar.SetSystemMessageHandler(func(ctx context.Context, rawJSON string) (string, error) {
		return h.HandleWebViewMessage(ctx, rawJSON)
	})
	return h
}

// SetBridge updates the underlying CoreBridge (e.g. after reconnecting).
func (h *SystemAppHost) SetBridge(bridge CoreBridge) {
	h.mu.Lock()
	h.bridge = bridge
	h.mu.Unlock()
}

// Close revokes every Core-side system-view grant held by this host.
func (h *SystemAppHost) Close() {
	h.mu.Lock()
	var tokens []string
	for k, g := range h.grants {
		if g != nil && g.token != "" {
			tokens = append(tokens, g.token)
		}
		delete(h.grants, k)
	}
	bridge := h.bridge
	h.mu.Unlock()

	if gb, ok := bridge.(SystemViewGrantBridge); ok {
		for _, tok := range tokens {
			gb.RevokeSystemViewGrant(tok)
		}
	}
}

func (h *SystemAppHost) nowLocked() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *SystemAppHost) handleViewLifecycle(event, viewID, appID string, _ uint64) {
	if strings.TrimSpace(viewID) == "" {
		return
	}
	switch event {
	case "close", "closed", "crash", "render_process_gone", "origin_changed", "refresh", "navigate":
		h.revokeGrantForView(viewID)
	}
	// If this was a refresh on a still-open built-in system App, the next call
	// (or OpenSystemApp) will lazily mint a fresh grant bound to the new NavEpoch.
	_ = appID
}

func (h *SystemAppHost) revokeGrantForView(viewID string) {
	h.mu.Lock()
	g, ok := h.grants[viewID]
	if ok {
		delete(h.grants, viewID)
	}
	bridge := h.bridge
	h.mu.Unlock()
	if ok && g != nil && g.token != "" {
		if gb, okGB := bridge.(SystemViewGrantBridge); okGB {
			gb.RevokeSystemViewGrant(g.token)
		}
	}
}

// OpenSystemApp opens a built-in system WebView App (Settings, Memory, Schedule,
// or Board) in the shared sidebar container and renders its offline HTML from a
// sanitized Core projection. Works identically with ZERO configured models (V2-44).
func (h *SystemAppHost) OpenSystemApp(appID string, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	spec, ok := LookupSystemAppSpec(appID)
	if !ok {
		return nil, fmt.Errorf("%w: %q is not a built-in system app", ErrSystemAppOnly, appID)
	}
	snap, err := h.sidebar.OpenApp(spec.AppID, proj, dark)
	if err != nil {
		return nil, err
	}
	if snap != nil && snap.Status != ViewStatusDegraded && snap.ViewID != "" {
		if b, okB := h.sidebar.BindingFor(spec.AppID); okB && !b.Revoked {
			_, _ = h.ensureViewGrant(spec, b)
		}
	}
	return snap, nil
}

// OpenAllBuiltinSystemApps opens Settings, Memory, Schedule, and Board in turn
// without invoking any model or external bridge (V2-44).
func (h *SystemAppHost) OpenAllBuiltinSystemApps(proj ViewSnapshotProjection, dark bool) (map[string]*SideAppSnapshot, error) {
	out := make(map[string]*SideAppSnapshot, 4)
	for _, spec := range BuiltinSystemAppSpecs() {
		snap, err := h.OpenSystemApp(spec.AppID, proj, dark)
		if err != nil {
			return out, err
		}
		out[spec.AppID] = snap
	}
	return out, nil
}

// RecordLocalEdit records pure local typing/scroll/focus inside a system App
// panel (EventClassUI): updates local draft only with ZERO Core writes, ZERO
// App Context calls, and ZERO Agent wakes (D82, V2-08, V2-16).
func (h *SystemAppHost) RecordLocalEdit(appID, draft string, scrollY float64) error {
	if _, ok := LookupSystemAppSpec(appID); !ok {
		return fmt.Errorf("%w: %s", ErrSystemAppOnly, appID)
	}
	if err := h.sidebar.SetPanelDraft(appID, draft); err != nil {
		return err
	}
	if scrollY >= 0 {
		_ = h.sidebar.SetPanelScroll(appID, scrollY)
	}
	h.sidebar.notifyInvalidate()
	h.mu.Lock()
	h.metrics.LocalUIEditCount++
	h.mu.Unlock()
	return nil
}

func (h *SystemAppHost) ensureViewGrant(spec SystemAppSpec, binding ViewBinding) (model.CallerIdentity, error) {
	id, _, err := h.ensureViewGrantWithToken(spec, binding)
	return id, err
}

func (h *SystemAppHost) ensureViewGrantWithToken(spec SystemAppSpec, binding ViewBinding) (model.CallerIdentity, string, error) {
	h.mu.Lock()
	if existing, ok := h.grants[binding.ViewID]; ok && existing != nil && existing.navEpoch == binding.NavEpoch && existing.appID == spec.AppID {
		id := existing.identity
		tok := existing.token
		h.mu.Unlock()
		return id, tok, nil
	}
	old := h.grants[binding.ViewID]
	delete(h.grants, binding.ViewID)
	bridge := h.bridge
	h.mu.Unlock()

	if old != nil && old.token != "" {
		if gb, ok := bridge.(SystemViewGrantBridge); ok {
			gb.RevokeSystemViewGrant(old.token)
		}
	}

	viewLabel := spec.AppID + "/" + binding.ViewID
	gb, ok := bridge.(SystemViewGrantBridge)
	if !ok || gb == nil {
		return model.CallerIdentity{}, "", fmt.Errorf("%w: bridge does not support server-side view grants", ErrSystemActionUnavailable)
	}
	ident, tok, err := gb.IssueSystemViewGrant(viewLabel, "", spec.AllowedCoreActions, nil)
	if err != nil {
		return model.CallerIdentity{}, "", err
	}

	// Verify the view is still live at the exact same epoch and handle concurrent
	// grant issuance without leaking an unrevoked Core token.
	liveBinding, stillExists := h.sidebar.BindingForViewID(binding.ViewID)
	if !stillExists || liveBinding.Revoked || liveBinding.NavEpoch != binding.NavEpoch {
		gb.RevokeSystemViewGrant(tok)
		return model.CallerIdentity{}, "", ErrViewChannelRevoked
	}

	var toRevoke string
	finalTok := tok
	h.mu.Lock()
	if cur, exists := h.grants[binding.ViewID]; exists && cur != nil {
		if cur.navEpoch == binding.NavEpoch && cur.appID == spec.AppID {
			// Another concurrent goroutine already installed a grant for this epoch;
			// reuse it and revoke our redundant token outside the lock.
			ident = cur.identity
			finalTok = cur.token
			toRevoke = tok
		} else {
			toRevoke = cur.token
			h.grants[binding.ViewID] = &activeViewGrant{
				appID:    spec.AppID,
				viewID:   binding.ViewID,
				navEpoch: binding.NavEpoch,
				identity: ident,
				token:    tok,
			}
		}
	} else {
		h.grants[binding.ViewID] = &activeViewGrant{
			appID:    spec.AppID,
			viewID:   binding.ViewID,
			navEpoch: binding.NavEpoch,
			identity: ident,
			token:    tok,
		}
	}
	h.mu.Unlock()
	if toRevoke != "" {
		gb.RevokeSystemViewGrant(toRevoke)
	}
	return ident, finalTok, nil
}

func (h *SystemAppHost) invalidateViewGrant(viewID, grantID string) {
	h.mu.Lock()
	g := h.grants[viewID]
	var toRevoke string
	if g != nil && (grantID == "" || g.identity.GrantID == grantID) {
		toRevoke = g.token
		delete(h.grants, viewID)
	}
	bridge := h.bridge
	h.mu.Unlock()
	if toRevoke != "" {
		if gb, ok := bridge.(SystemViewGrantBridge); ok && gb != nil {
			gb.RevokeSystemViewGrant(toRevoke)
		}
	}
}

func isStaleViewGrantAuthErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrViewChannelRevoked) {
		return true
	}
	var rbErr *RemoteBridgeError
	if errors.As(err, &rbErr) && rbErr.StatusCode == 401 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "(401 ") || strings.Contains(msg, "unauthorized")
}

func isConfigMutatingAction(action model.ActionName) bool {
	switch action {
	case model.ActionConfigSet, model.ActionConfigReset, model.ActionConfigRollback:
		return true
	default:
		return false
	}
}

// InvokeSystemAction validates that req originates from a live, unrevoked,
// host-trusted built-in system WebView App and dispatches req.Action through
// Core's single ActionBridge with least-privilege per-app action scoping.
func (h *SystemAppHost) InvokeSystemAction(ctx context.Context, req SystemAppActionRequest) (SystemAppActionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Verify view binding via SidebarManager (strict trust, epoch, origin, token).
	binding, exists := h.sidebar.BindingForViewID(req.ViewID)
	if !exists || binding.Revoked {
		h.recordRejection("", req.ViewID, req.NavEpoch, req.Origin, req.Action, req.TargetID, ErrViewChannelRevoked.Error())
		return SystemAppActionResult{Allowed: false, ViewID: req.ViewID, Action: req.Action}, ErrViewChannelRevoked
	}
	if binding.Trust != AppTrustSystem {
		h.recordRejection(binding.AppID, req.ViewID, req.NavEpoch, req.Origin, req.Action, req.TargetID, ErrSystemAppOnly.Error())
		return SystemAppActionResult{Allowed: false, AppID: binding.AppID, ViewID: req.ViewID, Action: req.Action}, ErrSystemAppOnly
	}
	spec, isSystemApp := LookupSystemAppSpec(binding.AppID)
	if !isSystemApp {
		h.recordRejection(binding.AppID, req.ViewID, req.NavEpoch, req.Origin, req.Action, req.TargetID, ErrSystemAppOnly.Error())
		return SystemAppActionResult{Allowed: false, AppID: binding.AppID, ViewID: req.ViewID, Action: req.Action}, ErrSystemAppOnly
	}
	if req.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(req.ChannelToken, binding.ChannelToken) {
		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, req.Origin, req.Action, req.TargetID, ErrViewChannelRevoked.Error())
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, ErrViewChannelRevoked
	}
	normOrigin, okOrigin := NormalizeOrigin(req.Origin)
	if !okOrigin || normOrigin != binding.Origin || normOrigin != spec.Origin {
		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, req.Origin, req.Action, req.TargetID, ErrViewOriginMismatch.Error())
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, ErrViewOriginMismatch
	}

	// 2. Enforce least-privilege per-app Core action allowlist (D86, V2-44, V2-72).
	if !slices.Contains(spec.AllowedCoreActions, req.Action) {
		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, ErrViewActionForbidden.Error())
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, fmt.Errorf("%w: %s is not granted to %s", ErrViewActionForbidden, req.Action, spec.AppID)
	}

	// 3. Marshal params safely and block any secret-reading/exfiltration attempt (V2-43).
	var rawParams json.RawMessage
	if req.Params != nil {
		switch v := req.Params.(type) {
		case json.RawMessage:
			rawParams = v
		case []byte:
			rawParams = json.RawMessage(v)
		default:
			encoded, err := json.Marshal(v)
			if err != nil {
				h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, err.Error())
				return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, err
			}
			rawParams = encoded
		}
	}

	// 4. Dispatch strictly through Core's ActionBridge (NO external TS Bridge, NO MCP hop, NO App Context).
	h.mu.Lock()
	bridge := h.bridge
	h.mu.Unlock()
	ab, okAB := bridge.(ActionBridge)
	if !okAB || ab == nil {
		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, ErrSystemActionUnavailable.Error())
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, ErrSystemActionUnavailable
	}

	caller, err := h.ensureViewGrant(spec, binding)
	if err != nil {
		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, err.Error())
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action}, err
	}

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		reqID = fmt.Sprintf("%s-%s-%d", spec.AppID, req.ViewID, h.nowLockedSafe().UnixNano())
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = "sysapp-" + spec.AppID
	}

	invokeReq := model.ActionInvokeRequest{
		ID:              reqID,
		ClientID:        clientID,
		RequestID:       reqID,
		ExpectedVersion: req.ExpectedVersion,
		Action:          req.Action,
		TargetID:        strings.TrimSpace(req.TargetID),
		Workspace:       strings.TrimSpace(req.Workspace),
		Params:          rawParams,
	}

	evClass := ClassifyActionEvent(req.Action)
	resp, invokeErr := ab.InvokeAction(ctx, caller, invokeReq)
	if invokeErr != nil && isStaleViewGrantAuthErr(invokeErr) {
		// If a remote Core restarted and wiped its in-memory AuthRegistry while
		// the local WebView binding is still live and matching, re-issue the
		// scoped view grant once and retry cleanly.
		if live, okLive := h.sidebar.BindingForViewID(req.ViewID); okLive && !live.Revoked &&
			live.NavEpoch == req.NavEpoch && constantTimeTokenEqual(req.ChannelToken, live.ChannelToken) {
			h.invalidateViewGrant(req.ViewID, caller.GrantID)
			if freshCaller, gErr := h.ensureViewGrant(spec, live); gErr == nil {
				caller = freshCaller
				resp, invokeErr = ab.InvokeAction(ctx, caller, invokeReq)
			}
		}
	}
	if invokeErr != nil {
		// Detect optimistic version conflict -> preserve user's draft without silent overwrite (Issue #17, V2-09).
		if isVersionConflictErr(invokeErr) {
			expV := int64(0)
			if req.ExpectedVersion != nil {
				expV = *req.ExpectedVersion
			}
			objID := strings.TrimSpace(req.TargetID)
			if objID == "" {
				objID = string(req.Action)
			}
			draft := req.UserDraft
			if draft == "" {
				if pSnap, okP := h.sidebar.PanelForViewID(req.ViewID); okP {
					draft = pSnap.LocalDraft
				}
			}
			if draft != "" {
				_ = h.sidebar.SetPanelDraft(spec.AppID, draft)
			}
			conflict := DraftConflict{
				AppID:           spec.AppID,
				ObjectID:        objID,
				Action:          string(req.Action),
				ExpectedVersion: expV,
				CurrentVersion:  extractCurrentVersion(invokeErr),
				UserDraft:       draft,
				Reason:          invokeErr.Error(),
				RecordedAt:      h.nowLockedSafe().UTC(),
			}
			h.mu.Lock()
			h.conflicts[spec.AppID+":"+objID] = conflict
			h.metrics.DraftConflictsPreserved++
			h.metrics.RejectedCalls++
			h.recordAuditLocked(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, objID, caller.SourceLabel(), false, "version_conflict_draft_preserved")
			h.mu.Unlock()
			return SystemAppActionResult{
				Allowed:    false,
				AppID:      spec.AppID,
				ViewID:     req.ViewID,
				Action:     req.Action,
				Source:     caller.SourceLabel(),
				EventClass: evClass,
				WokeAgent:  false,
				Conflict:   &conflict,
			}, fmt.Errorf("%w: %v", ErrSystemDraftConflict, invokeErr)
		}

		h.recordRejection(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, invokeErr.Error())
		if isSecretReadErr(invokeErr) {
			return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action, Source: caller.SourceLabel()}, fmt.Errorf("%w: %v", ErrSystemSecretReadForbidden, invokeErr)
		}
		return SystemAppActionResult{Allowed: false, AppID: spec.AppID, ViewID: req.ViewID, Action: req.Action, Source: caller.SourceLabel()}, invokeErr
	}

	// Clear any prior draft conflict on this object once a fresh version succeeds.
	objKey := spec.AppID + ":" + strings.TrimSpace(req.TargetID)
	if strings.TrimSpace(req.TargetID) == "" {
		objKey = spec.AppID + ":" + string(req.Action)
	}

	effective := strings.TrimSpace(resp.Effective)
	if effective == "" {
		switch evClass {
		case EventClassPerception:
			effective = "next_turn"
		case EventClassControl:
			effective = "immediate_control"
		default:
			if resp.Changed {
				effective = "immediate"
			} else {
				effective = "unchanged"
			}
		}
	}

	h.mu.Lock()
	delete(h.conflicts, objKey)
	h.metrics.InternalActionCalls++
	switch evClass {
	case EventClassControl:
		h.metrics.ControlPathCount++
	case EventClassPerception:
		h.metrics.PerceptionUpdateCount++
	}
	if resp.Changed {
		h.rememberEchoOpLocked(reqID)
		if isConfigMutatingAction(req.Action) {
			if cfgVer := extractConfigVersion(resp.Data); cfgVer > 0 {
				h.rememberEchoOpLocked(fmt.Sprintf("config:v%d", cfgVer))
				if cfgVer > h.lastCfgVer {
					h.lastCfgVer = cfgVer
				}
			}
		}
	}
	h.recordAuditLocked(spec.AppID, req.ViewID, req.NavEpoch, normOrigin, req.Action, req.TargetID, resp.Source, true, "ok")
	h.mu.Unlock()

	// Clear the Schedule reminder form draft once a new reminder is saved ONLY
	// if the stored draft still matches what was submitted, so any newer text
	// typed by the user while reminder.add was in flight is never lost.
	if req.Action == model.ActionReminderAdd && resp.Changed {
		if panel, okP := h.sidebar.PanelForViewID(req.ViewID); okP &&
			reminderDraftMatchesSubmitted(panel.LocalDraft, req.UserDraft, rawParams) {
			if err := h.sidebar.SetPanelDraft(spec.AppID, ""); err == nil {
				h.sidebar.notifyInvalidate()
			}
		}
	}

	return SystemAppActionResult{
		Allowed:            true,
		AppID:              spec.AppID,
		ViewID:             req.ViewID,
		Action:             req.Action,
		Source:             resp.Source,
		Changed:            resp.Changed,
		Replayed:           resp.Replayed,
		Effective:          effective,
		EventClass:         evClass,
		WokeAgent:          false,
		UsedExternalBridge: false,
		UsedMCPHop:         false,
		UsedAppContext:     false,
		Data:               resp.Data,
	}, nil
}

// SubmitProtectedSecret writes a sensitive credential strictly through the
// protected input channel of Settings App or native recovery without ever
// writing the plaintext secret into events, chat, history, or audit logs (V2-43).
func (h *SystemAppHost) SubmitProtectedSecret(req SystemAppSecretRequest) (model.ConfigView, error) {
	if req.ViaRecovery {
		// Recovery path is allowed only when WebView is unavailable or degraded.
		sbSnap := h.sidebar.Snapshot()
		if sbSnap.BackendAvailable && (sbSnap.ActivePanel == nil || sbSnap.ActivePanel.Status != ViewStatusDegraded) {
			h.recordRejection("recovery", "", 0, "", model.ActionConfigSet, req.Key, ErrSystemProtectedSecretOnly.Error())
			return model.ConfigView{}, ErrSystemProtectedSecretOnly
		}
	} else {
		binding, exists := h.sidebar.BindingForViewID(req.ViewID)
		if !exists || binding.Revoked {
			h.recordRejection("", req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, req.Key, ErrViewChannelRevoked.Error())
			return model.ConfigView{}, ErrViewChannelRevoked
		}
		if binding.Trust != AppTrustSystem || binding.AppID != SystemAppSettingsID {
			h.recordRejection(binding.AppID, req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, req.Key, ErrSystemProtectedSecretOnly.Error())
			return model.ConfigView{}, ErrSystemProtectedSecretOnly
		}
		if req.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(req.ChannelToken, binding.ChannelToken) {
			h.recordRejection(binding.AppID, req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, req.Key, ErrViewChannelRevoked.Error())
			return model.ConfigView{}, ErrViewChannelRevoked
		}
		normOrigin, okOrigin := NormalizeOrigin(req.Origin)
		if !okOrigin || normOrigin != binding.Origin {
			h.recordRejection(binding.AppID, req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, req.Key, ErrViewOriginMismatch.Error())
			return model.ConfigView{}, ErrViewOriginMismatch
		}
	}

	h.mu.Lock()
	bridge := h.bridge
	h.mu.Unlock()
	psb, ok := bridge.(ProtectedSecretBridge)
	if !ok || psb == nil {
		return model.ConfigView{}, ErrSystemActionUnavailable
	}
	auditAppID := SystemAppSettingsID
	auditSource := "protected_input"
	if req.ViaRecovery {
		auditAppID = "recovery"
		auditSource = "native_recovery"
	}
	view, err := psb.SetProtectedSecret(req.Key, req.Value)
	if err != nil {
		h.recordRejection(auditAppID, req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, req.Key, "protected_secret_failed")
		return model.ConfigView{}, err
	}
	h.mu.Lock()
	h.metrics.ProtectedSecretsWritten++
	if req.ViaRecovery {
		h.metrics.RecoveryActionCalls++
	}
	if view.Version > 0 {
		h.rememberEchoOpLocked(fmt.Sprintf("config:v%d", view.Version))
		if view.Version > h.lastCfgVer {
			h.lastCfgVer = view.Version
		}
	}
	// NEVER log req.Value in audit entries!
	h.recordAuditLocked(auditAppID, req.ViewID, req.NavEpoch, req.Origin, model.ActionConfigSet, "secret:"+strings.TrimSpace(req.Key), auditSource, true, "secret_configured_redacted")
	h.mu.Unlock()

	return view, nil
}

// HandleWebViewMessage processes an interactive JSON request emitted by a
// mounted built-in system WebView App (via mygo.BindAs or FakeWebViewInstance.SimulateMessage).
// Every call is authenticated against the host's live ViewBinding before
// invoking InvokeSystemAction, SubmitProtectedSecret, VerifyAgreementSource,
// or RecordLocalEdit (D86, V2-15, V2-16, V2-43, V2-44).
func (h *SystemAppHost) HandleWebViewMessage(ctx context.Context, rawJSON string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var msg SystemWebViewMessage
	if err := json.Unmarshal([]byte(rawJSON), &msg); err != nil {
		reply := SystemWebViewReply{OK: false, Error: "invalid system webview message json"}
		b, _ := json.Marshal(reply)
		return string(b), err
	}

	encodeReply := func(rep SystemWebViewReply, err error) (string, error) {
		if err != nil && rep.Error == "" {
			rep.Error = err.Error()
		}
		b, _ := json.Marshal(rep)
		return string(b), err
	}

	switch strings.TrimSpace(msg.Kind) {
	case "local_draft":
		binding, exists := h.sidebar.BindingForViewID(msg.ViewID)
		if !exists || binding.Revoked || binding.Trust != AppTrustSystem ||
			msg.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(msg.ChannelToken, binding.ChannelToken) {
			return encodeReply(SystemWebViewReply{OK: false, Kind: "local_draft", EventClass: EventClassUI}, ErrViewChannelRevoked)
		}
		normOrigin, okOrig := NormalizeOrigin(msg.Origin)
		if !okOrig || normOrigin != binding.Origin {
			return encodeReply(SystemWebViewReply{OK: false, Kind: "local_draft", EventClass: EventClassUI}, ErrViewOriginMismatch)
		}
		scrollY := -1.0
		if msg.ScrollY != nil {
			scrollY = *msg.ScrollY
		}
		if err := h.RecordLocalEdit(binding.AppID, msg.UserDraft, scrollY); err != nil {
			return encodeReply(SystemWebViewReply{OK: false, Kind: "local_draft", EventClass: EventClassUI}, err)
		}
		return encodeReply(SystemWebViewReply{
			OK:         true,
			Kind:       "local_draft",
			EventClass: EventClassUI,
			WokeAgent:  false,
		}, nil)

	case "protected_secret":
		view, err := h.SubmitProtectedSecret(SystemAppSecretRequest{
			ViewID:       msg.ViewID,
			NavEpoch:     msg.NavEpoch,
			Origin:       msg.Origin,
			ChannelToken: msg.ChannelToken,
			Key:          msg.SecretKey,
			Value:        msg.SecretValue,
		})
		if err != nil {
			return encodeReply(SystemWebViewReply{OK: false, Kind: "protected_secret", Action: model.ActionConfigSet, EventClass: EventClassState}, err)
		}
		return encodeReply(SystemWebViewReply{
			OK:         true,
			Kind:       "protected_secret",
			Action:     model.ActionConfigSet,
			Source:     "protected_input",
			Changed:    true,
			Effective:  "next_segment",
			EventClass: EventClassState,
			WokeAgent:  false,
			Data:       view,
		}, nil)

	case "verify_agreement":
		prov, err := h.VerifyAgreementSource(ctx, SystemAppActionRequest{
			ViewID:       msg.ViewID,
			NavEpoch:     msg.NavEpoch,
			Origin:       msg.Origin,
			ChannelToken: msg.ChannelToken,
		}, model.Agreement{
			ID:          msg.TargetID,
			SourceMsgID: msg.SourceMsgID,
		})
		if err != nil {
			return encodeReply(SystemWebViewReply{OK: false, Kind: "verify_agreement", Action: model.ActionHistoryGet, Provenance: &prov}, err)
		}
		return encodeReply(SystemWebViewReply{
			OK:         prov.Verified,
			Kind:       "verify_agreement",
			Action:     model.ActionHistoryGet,
			EventClass: EventClassState,
			WokeAgent:  false,
			Provenance: &prov,
		}, nil)

	case "action", "":
		res, err := h.InvokeSystemAction(ctx, SystemAppActionRequest{
			ViewID:          msg.ViewID,
			NavEpoch:        msg.NavEpoch,
			Origin:          msg.Origin,
			ChannelToken:    msg.ChannelToken,
			RequestID:       msg.RequestID,
			Action:          msg.Action,
			TargetID:        msg.TargetID,
			Workspace:       msg.Workspace,
			ExpectedVersion: msg.ExpectedVersion,
			Params:          msg.Params,
			UserDraft:       msg.UserDraft,
		})
		if err != nil {
			return encodeReply(SystemWebViewReply{
				OK:         false,
				Kind:       "action",
				Action:     msg.Action,
				Source:     res.Source,
				EventClass: res.EventClass,
				WokeAgent:  false,
				Conflict:   res.Conflict,
			}, err)
		}
		return encodeReply(SystemWebViewReply{
			OK:         true,
			Kind:       "action",
			Action:     res.Action,
			Source:     res.Source,
			Changed:    res.Changed,
			Effective:  res.Effective,
			EventClass: res.EventClass,
			WokeAgent:  false,
			Data:       res.Data,
		}, nil)

	default:
		return encodeReply(SystemWebViewReply{OK: false, Kind: msg.Kind}, fmt.Errorf("%w: unsupported message kind %q", ErrViewActionForbidden, msg.Kind))
	}
}

// VerifyAgreementSource verifies that a standing agreement references an actual
// local master message in Core's segment history, working even when external
// search indices are offline (V2-09).
func (h *SystemAppHost) VerifyAgreementSource(ctx context.Context, req SystemAppActionRequest, ag model.Agreement) (AgreementProvenanceCheck, error) {
	srcID := strings.TrimSpace(ag.SourceMsgID)
	if srcID == "" {
		return AgreementProvenanceCheck{
			AgreementID:   ag.ID,
			Verified:      false,
			FailureReason: "missing source_msg_id",
		}, nil
	}
	req.Action = model.ActionHistoryGet
	req.TargetID = srcID
	req.Params = nil
	res, err := h.InvokeSystemAction(ctx, req)
	if err != nil {
		return AgreementProvenanceCheck{
			AgreementID:   ag.ID,
			SourceMsgID:   srcID,
			Verified:      false,
			FailureReason: err.Error(),
		}, err
	}
	msg, ok := decodeHistoryMessage(res.Data)
	if !ok {
		return AgreementProvenanceCheck{
			AgreementID:   ag.ID,
			SourceMsgID:   srcID,
			Verified:      false,
			FailureReason: "unable to decode source history message",
		}, nil
	}
	verified := msg.Speaker == model.SpeakerMaster && strings.TrimSpace(msg.Text) != ""
	reason := ""
	if !verified {
		reason = fmt.Sprintf("source message speaker is %q, not master", msg.Speaker)
	}
	return AgreementProvenanceCheck{
		AgreementID:   ag.ID,
		SourceMsgID:   srcID,
		Verified:      verified,
		Speaker:       string(msg.Speaker),
		OriginalText:  msg.Text,
		SegmentID:     msg.SegmentID,
		FailureReason: reason,
	}, nil
}

// HandleCoreEvent processes an incoming Core event for echo deduplication and
// selective view refresh. It NEVER triggers a second Core write, NEVER forges a
// master message, and NEVER wakes the Agent (D82, V2-15, V2-16, V2-42).
func (h *SystemAppHost) HandleCoreEvent(ev model.Event) SystemAppEventOutcome {
	evClass := ClassifyCoreEvent(ev)
	out := SystemAppEventOutcome{
		Kind:           ev.Kind,
		EventClass:     evClass,
		WokeAgent:      false,
		TriggeredWrite: false,
	}

	h.mu.Lock()
	if ev.InstanceID != "" && h.lastInstanceID != "" && ev.InstanceID != h.lastInstanceID {
		h.lastSeq = 0
		h.lastCfgVer = 0
		h.seenOps = make(map[string]struct{})
		h.seenOpOrder = nil
		// Previous Core instance's in-memory AuthRegistry is gone; drop stale cached grants
		// so the next system App action mints a fresh view grant on the new Core instance.
		h.grants = make(map[string]*activeViewGrant)
	}
	if ev.InstanceID != "" {
		h.lastInstanceID = ev.InstanceID
	}
	// Deduplicate by monotonic event sequence number if already seen.
	if ev.Kind != model.EventSnapshot && ev.Seq > 0 && ev.Seq <= h.lastSeq {
		h.metrics.EchoDeduplicatedCount++
		h.mu.Unlock()
		out.EchoSkipped = true
		return out
	}
	if ev.Seq > h.lastSeq {
		h.lastSeq = ev.Seq
	}

	// Deduplicate config echo notifications matching an already-confirmed opID or version (V2-15, V2-42).
	if ev.Kind == model.EventConfigChanged && ev.ConfigChange != nil {
		verKey := fmt.Sprintf("config:v%d", ev.ConfigChange.Version)
		opKey := strings.TrimSpace(ev.ConfigChange.OpID)
		_, seenVer := h.seenOps[verKey]
		_, seenOp := h.seenOps[opKey]
		if (opKey != "" && seenOp) || (ev.ConfigChange.Version > 0 && (seenVer || ev.ConfigChange.Version <= h.lastCfgVer)) {
			h.metrics.EchoDeduplicatedCount++
			h.mu.Unlock()
			out.EchoSkipped = true
			return out
		}
		if ev.ConfigChange.Version > h.lastCfgVer {
			h.lastCfgVer = ev.ConfigChange.Version
		}
		if ev.ConfigChange.Version > 0 {
			h.rememberEchoOpLocked(verKey)
		}
		if opKey != "" {
			h.rememberEchoOpLocked(opKey)
		}
	}
	h.mu.Unlock()

	// Determine which open built-in system Apps should refresh their view state.
	var targetApps []string
	switch ev.Kind {
	case model.EventConfigChanged, model.EventAgentsUpdated, model.EventStatusChanged:
		targetApps = []string{SystemAppSettingsID}
	case model.EventMemoryChanged, model.EventSegmentChanged:
		targetApps = []string{SystemAppMemoryID}
	case model.EventReminderChanged, model.EventReminderNotification, model.EventReflexRuleChanged, model.EventReflexNotification:
		targetApps = []string{SystemAppScheduleID}
	case model.EventTaskChanged, model.EventWorkspaceChanged, model.EventBranchHeadChanged:
		targetApps = []string{SystemAppBoardID}
	case model.EventSnapshot:
		targetApps = []string{SystemAppSettingsID, SystemAppMemoryID, SystemAppScheduleID, SystemAppBoardID}
	default:
		return out
	}

	sbSnap := h.sidebar.Snapshot()
	openSet := make(map[string]SideAppSnapshot, len(sbSnap.OpenTabs))
	for _, tab := range sbSnap.OpenTabs {
		openSet[tab.AppID] = tab
	}

	for _, appID := range targetApps {
		tab, isOpen := openSet[appID]
		if !isOpen {
			continue
		}
		// Never overwrite an unsaved user draft during background event refresh (Issue #17, V2-08).
		if strings.TrimSpace(tab.LocalDraft) != "" {
			out.DraftPreserved = true
		}
		out.ViewsRefreshed = append(out.ViewsRefreshed, appID)
	}

	if len(out.ViewsRefreshed) > 0 {
		h.mu.Lock()
		h.metrics.ViewRefreshCount += len(out.ViewsRefreshed)
		h.mu.Unlock()
	}
	return out
}

// InspectRecoveryStatus builds the model-free diagnostic status for the minimal
// native recovery entry when WebView is unavailable (V2-44, operations.md §4).
func (h *SystemAppHost) InspectRecoveryStatus(ctx context.Context) MinimalRecoveryStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	sbSnap := h.sidebar.Snapshot()
	st := MinimalRecoveryStatus{
		WebViewAvailable:  sbSnap.BackendAvailable,
		UnavailableReason: sbSnap.UnavailableReason,
		ModelRequired:     false,
		CLICommands: []string{
			"dorothy status",
			"dorothy config get",
			"dorothy config history",
			"dorothy config rollback --version <v>",
			"dorothy reminder list",
		},
		UpdatedAt: h.nowLockedSafe().UTC(),
	}
	if st.UnavailableReason == "" && sbSnap.ActivePanel != nil && sbSnap.ActivePanel.DegradedReason != "" {
		st.UnavailableReason = sbSnap.ActivePanel.DegradedReason
	}

	h.mu.Lock()
	bridge := h.bridge
	h.mu.Unlock()
	if bridge == nil {
		return st
	}
	snap := bridge.Snapshot()
	reachable := true
	if connBridge, ok := bridge.(interface{ Connected() bool }); ok {
		reachable = connBridge.Connected()
	}
	st.CoreReachable = reachable
	st.SavedHarness = snap.Config.Harness.Kind
	st.SavedModel = snap.Config.Harness.Model
	st.ActualHarness = snap.Status.ActualHarness
	st.ActualModel = snap.Status.ActualModel
	st.WaitingReason = snap.Status.WaitingReason
	st.PendingQueue = snap.Status.PendingQueue
	st.LastError = snap.Status.LastError
	for _, r := range snap.Reminders {
		if r.Status == model.ReminderActive {
			st.ActiveReminders++
		}
	}

	if ab, ok := bridge.(ActionBridge); ok {
		owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "native_recovery"}
		if resp, err := ab.InvokeAction(ctx, owner, model.ActionInvokeRequest{Action: model.ActionConfigGet}); err == nil {
			if cv, okCV := decodeConfigView(resp.Data); okCV {
				st.ConfigVersion = cv.Version
				st.SecretsConfigured = cv.SecretsConfigured
				if cv.Saved != nil {
					st.SavedHarness = cv.Saved.Harness
					st.SavedModel = cv.Saved.Model
				}
				if cv.Actual != nil {
					st.ActualHarness = cv.Actual.Harness
					st.ActualModel = cv.Actual.Model
				}
				if cv.WaitingReason != "" {
					st.WaitingReason = cv.WaitingReason
				}
			}
		}
		if resp, err := ab.InvokeAction(ctx, owner, model.ActionInvokeRequest{Action: model.ActionConfigHistory}); err == nil {
			if revs, okR := decodeConfigRevisions(resp.Data); okR {
				for _, r := range revs {
					st.RollbackVersions = append(st.RollbackVersions, r.Version)
				}
			}
		}
		if resp, err := ab.InvokeAction(ctx, owner, model.ActionInvokeRequest{Action: model.ActionReflexList}); err == nil {
			if rules, okR := decodeReflexRules(resp.Data); okR {
				for _, r := range rules {
					if r.Status == model.ReflexRuleEnabled {
						st.ActiveReflexes++
					}
				}
			}
		}
	}
	return st
}

// ExecuteRecoveryAction invokes a safe config repair or diagnostic action from
// the minimal native recovery entry (when WebView is unavailable/degraded)
// through the exact same Core ActionBridge and event rules (operations.md §4, V2-44).
func (h *SystemAppHost) ExecuteRecoveryAction(ctx context.Context, action model.ActionName, params any, expectedVersion *int64) (model.ActionInvokeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	allowed := map[model.ActionName]bool{
		model.ActionStatusGet:      true,
		model.ActionConfigGet:      true,
		model.ActionConfigDescribe: true,
		model.ActionConfigSet:      true,
		model.ActionConfigReset:    true,
		model.ActionConfigHistory:  true,
		model.ActionConfigRollback: true,
		model.ActionHarnessList:    true,
		model.ActionHarnessStatus:  true,
		model.ActionHarnessProbe:   true,
		model.ActionModelPolicySet: true,
		model.ActionReminderList:   true,
	}
	if !allowed[action] {
		return model.ActionInvokeResponse{}, fmt.Errorf("%w: recovery entry does not permit %s", ErrViewActionForbidden, action)
	}
	h.mu.Lock()
	bridge := h.bridge
	h.mu.Unlock()
	ab, ok := bridge.(ActionBridge)
	if !ok || ab == nil {
		return model.ActionInvokeResponse{}, ErrSystemActionUnavailable
	}
	var rawParams json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rawParams = encoded
	}
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "native_recovery"}
	resp, err := ab.InvokeAction(ctx, owner, model.ActionInvokeRequest{
		ClientID:        "native-recovery",
		RequestID:       fmt.Sprintf("recovery-%s-%d", action, h.nowLockedSafe().UnixNano()),
		ExpectedVersion: expectedVersion,
		Action:          action,
		Params:          rawParams,
	})
	if err != nil {
		h.recordRejection("recovery", "", 0, "", action, "", err.Error())
		return model.ActionInvokeResponse{}, err
	}
	h.mu.Lock()
	h.metrics.RecoveryActionCalls++
	if resp.Changed {
		if v := extractConfigVersion(resp.Data); v > 0 {
			h.rememberEchoOpLocked(fmt.Sprintf("config:v%d", v))
			if v > h.lastCfgVer {
				h.lastCfgVer = v
			}
		}
	}
	h.recordAuditLocked("recovery", "", 0, "", action, "", resp.Source, true, "ok")
	h.mu.Unlock()
	return resp, nil
}

// Conflicts returns all active preserved-draft version conflicts.
func (h *SystemAppHost) Conflicts() []DraftConflict {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]DraftConflict, 0, len(h.conflicts))
	for _, c := range h.conflicts {
		out = append(out, c)
	}
	return out
}

// ClearConflict clears a resolved draft conflict for (appID, objectID).
func (h *SystemAppHost) ClearConflict(appID, objectID string) {
	h.mu.Lock()
	delete(h.conflicts, appID+":"+objectID)
	h.mu.Unlock()
}

// Metrics returns a copy of SystemAppHost's verifiable counters.
func (h *SystemAppHost) Metrics() SystemAppMetrics {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.metrics
}

// AuditLog returns a copy of sanitized system-App audit entries.
func (h *SystemAppHost) AuditLog() []SystemAppAuditEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]SystemAppAuditEntry, len(h.auditLog))
	copy(out, h.auditLog)
	return out
}

func (h *SystemAppHost) nowLockedSafe() time.Time {
	h.mu.Lock()
	fn := h.nowFn
	h.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (h *SystemAppHost) rememberEchoOpLocked(key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if _, exists := h.seenOps[key]; exists {
		return
	}
	h.seenOps[key] = struct{}{}
	h.seenOpOrder = append(h.seenOpOrder, key)
	if len(h.seenOpOrder) > maxEchoLedgerEntries {
		evict := h.seenOpOrder[0]
		h.seenOpOrder = h.seenOpOrder[1:]
		delete(h.seenOps, evict)
	}
}

func (h *SystemAppHost) recordRejection(appID, viewID string, epoch uint64, origin string, action model.ActionName, targetID, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.metrics.RejectedCalls++
	h.recordAuditLocked(appID, viewID, epoch, origin, action, targetID, "", false, reason)
}

func (h *SystemAppHost) recordAuditLocked(appID, viewID string, epoch uint64, origin string, action model.ActionName, targetID, source string, allowed bool, reason string) {
	entry := SystemAppAuditEntry{
		Timestamp: h.nowLocked(),
		AppID:     appID,
		ViewID:    viewID,
		NavEpoch:  epoch,
		Origin:    origin,
		Action:    action,
		TargetID:  targetID,
		Source:    source,
		Allowed:   allowed,
		Reason:    reason,
	}
	if len(h.auditLog) >= maxSystemAppAuditEntries {
		h.auditLog = append(h.auditLog[1:], entry)
	} else {
		h.auditLog = append(h.auditLog, entry)
	}
}

func reminderDraftMatchesSubmitted(currentDraft, submittedDraft string, rawParams json.RawMessage) bool {
	if currentDraft == "" {
		return false
	}
	if submittedDraft != "" {
		return currentDraft == submittedDraft
	}
	var addReq struct {
		Text        string `json:"text"`
		UnlessReply string `json:"unless_reply"`
	}
	if len(rawParams) == 0 || json.Unmarshal(rawParams, &addReq) != nil {
		return false
	}
	if addReq.Text != "" && currentDraft == addReq.Text {
		return true
	}
	if addReq.Text != "" || addReq.UnlessReply != "" {
		encoded, err := json.Marshal(struct {
			Text        string `json:"text"`
			UnlessReply string `json:"unless_reply"`
		}{
			Text:        addReq.Text,
			UnlessReply: addReq.UnlessReply,
		})
		if err == nil && currentDraft == "reminder-v1:"+string(encoded) {
			return true
		}
	}
	return false
}

func isVersionConflictErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "version_conflict") || strings.Contains(msg, "version conflict")
}

func isSecretReadErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "secret_read_forbidden")
}

func extractCurrentVersion(err error) int64 {
	if err == nil {
		return 0
	}
	var rbErr *RemoteBridgeError
	if errors.As(err, &rbErr) && rbErr.Details != nil {
		if m, ok := rbErr.Details.(map[string]any); ok {
			if v, okV := m["current_version"].(float64); okV {
				return int64(v)
			}
		}
	}
	raw, mErr := json.Marshal(err)
	if mErr == nil {
		var probe struct {
			Details struct {
				CurrentVersion int64 `json:"current_version"`
			} `json:"Details"`
		}
		if json.Unmarshal(raw, &probe) == nil && probe.Details.CurrentVersion > 0 {
			return probe.Details.CurrentVersion
		}
	}
	return 0
}

func extractConfigVersion(data any) int64 {
	if data == nil {
		return 0
	}
	switch v := data.(type) {
	case model.ConfigView:
		return v.Version
	case *model.ConfigView:
		if v != nil {
			return v.Version
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0
	}
	var probe struct {
		Version int64 `json:"version"`
	}
	if json.Unmarshal(raw, &probe) == nil {
		return probe.Version
	}
	return 0
}

func decodeConfigView(data any) (model.ConfigView, bool) {
	if data == nil {
		return model.ConfigView{}, false
	}
	switch v := data.(type) {
	case model.ConfigView:
		return v, true
	case *model.ConfigView:
		if v != nil {
			return *v, true
		}
		return model.ConfigView{}, false
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return model.ConfigView{}, false
	}
	var out model.ConfigView
	if err := json.Unmarshal(raw, &out); err != nil {
		return model.ConfigView{}, false
	}
	return out, true
}

func decodeConfigRevisions(data any) ([]model.ConfigRevision, bool) {
	if data == nil {
		return nil, false
	}
	if v, ok := data.([]model.ConfigRevision); ok {
		return v, true
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, false
	}
	var out []model.ConfigRevision
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return out, true
}

func decodeHistoryMessage(data any) (model.HistoryMessage, bool) {
	if data == nil {
		return model.HistoryMessage{}, false
	}
	switch v := data.(type) {
	case model.HistoryMessage:
		return v, true
	case *model.HistoryMessage:
		if v != nil {
			return *v, true
		}
		return model.HistoryMessage{}, false
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return model.HistoryMessage{}, false
	}
	var out model.HistoryMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return model.HistoryMessage{}, false
	}
	return out, true
}

func decodeReflexRules(data any) ([]model.ReflexRule, bool) {
	if data == nil {
		return nil, false
	}
	if v, ok := data.([]model.ReflexRule); ok {
		return v, true
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, false
	}
	var out []model.ReflexRule
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return out, true
}
