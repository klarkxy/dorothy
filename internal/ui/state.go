package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"dorothy/internal/model"
	"dorothy/internal/persona"
)

type attachmentKind string

const (
	attachFile     attachmentKind = "file"
	attachImage    attachmentKind = "image"
	attachFolder   attachmentKind = "folder"
	attachExternal attachmentKind = "external"
)

// ComposerAttachment is either a local file/image/folder path or an explicitly
// attached external App material snippet carrying untrusted provenance metadata (V2-25).
type ComposerAttachment struct {
	ID           string
	Path         string
	Kind         attachmentKind
	Title        string
	Preview      string
	Content      string
	SourceOrigin string
	ViewID       string
	AppID        string
	ObjectRef    string
	AttachedAt   time.Time
}

const defaultModelID = "default"

var (
	relDaysRe        = regexp.MustCompile(`^\+?(\d+)d$`)
	slugSanitizeRe   = regexp.MustCompile(`[^a-z0-9_-]+`)
	effortOrderIndex = map[string]int{
		"none":      0,
		"off":       0,
		"minimal":   1,
		"min":       1,
		"low":       2,
		"medium":    3,
		"med":       3,
		"normal":    3,
		"high":      4,
		"xhigh":     5,
		"very_high": 5,
		"max":       6,
		"ultra":     7,
	}
)

// State is the thread-safe UI projection hydrated from CoreBridge.Snapshot and
// updated incrementally from Core events.
type State struct {
	mu     sync.Mutex
	bridge CoreBridge

	// Projection from Core
	instanceID           string
	lastEventSeq         uint64
	status               model.RuntimeStatus
	config               model.AppConfig
	agents               []model.DiscoveredAgent
	messages             []model.HistoryMessage
	agreements           []model.Agreement
	cognitions           []model.Cognition
	reminders            []model.Reminder
	reminderTriggers     []model.ReminderTrigger
	dream                model.DreamState
	segment              model.SegmentState
	branches             []model.BranchRefState
	workspaces           []model.Workspace
	tasks                []model.ManagedTask
	pendingNotifications []model.PendingNotification

	// Client-local navigation, selection, and conflict state (never synced across clients, V2-47, V2-48)
	activeBranchRef     string
	selectedWorkspaceID string
	selectedTaskID      string
	localSelection      string
	conflictBanner      string
	coreOffline         bool

	// Live streaming turn buffer
	streamTextBuffer          strings.Builder
	streamThoughtBuffer       strings.Builder
	StreamingText             string
	StreamingThought          string
	StreamingThoughtStartedAt time.Time
	StreamingThoughtEndedAt   time.Time
	StreamingPlan             []model.PlanEntry
	StreamingTools            []model.ToolStep
	ActiveToolTitle           string
	activeToolSteps           []string
	streamingActive           bool

	// Stream disclosure & dismissal state
	expandedThoughts   map[string]bool
	expandedToolLists  map[string]bool
	expandedToolRows   map[string]bool
	expandedSegments   map[string]bool
	dismissedReminders map[string]bool
	dismissedWelcome   bool

	// Overlays, sheets, and banners
	activeOverlay       OverlayKind
	memorySubTab        int // 0 = 约定, 1 = 认知
	expandedCognitionID string
	settingsPersonaOpen bool
	settingsFontsOpen   bool
	settingsAdvanced    bool
	errorBanner         string
	reminderBanner      string
	reminderBannerAt    time.Time

	// Agent & model picker sheet state
	pickerOrigin          OverlayKind
	pickerAgentID         string
	pickerModelQuery      string
	pickerEffortDraft     string
	pickerEffortSlider    float64
	pickerShowUninstalled bool
	pickerShowAddCustom   bool
	customNameInput       string
	customCmdInput        string
	customArgsInput       string
	customFormError       string
	probedOnOpen          map[string]bool

	// Composer & form drafts
	chatInput              string
	attachments            []ComposerAttachment
	addressInput           string
	addressFocused         bool
	personaInput           string
	reminderWhenInput      string
	reminderTextInput      string
	reminderCustomTimeOpen bool
	reminderFormError      string
	magpieURLInput         string
	settingsSaved          string
	connectURLDraft        string
	steeringForkID         string
	steeringForkTitle      string
	summaryCards           []SummaryCardTarget

	// Window controls for frameless header
	windowControls *WindowControls

	// Side App WebView container & navigation shell (P2-14 / P2-15 / P2-16 / P2-17)
	sidebar                  *SidebarManager
	kanban                   *KanbanApp
	systemApps               *SystemAppHost
	deepViewSide             *DeepViewSideAppHost
	deepViewPin              *DeepViewPinHost
	lastConfigChange         *model.ConfigChangeMeta
	reflexRules              []model.ReflexRule
	mcpApps                  *MCPAppHost
	lastSystemDark           bool
	chatFollowEnd            bool
	chatScrollSavedRow       int
	restoreChatScrollPending bool
	restoreComposerFocus     bool

	// mygo widget state
	chatList       ui.ListState
	md             markdown.Options
	deepView       *deepViewStore
	deepViewMsgKey string

	// GV-02 DeepUI streaming turn identity, one-time migration, and draft protection
	streamTurnSeq             uint64
	activeStreamTurnID        string
	activeStreamWorkspace     string
	activeStreamSegment       string
	activeStreamAborted       bool
	pendingMigrationTurnID    string
	pendingMigrationWorkspace string
	pendingMigrationSegment   string
	deepViewStreaming         bool
	deepViewBlockOrdinal      int
	deepViewMsgSegmentID      string
	pendingDeepViewDraft      *DeepViewDraftProposal

	// clock allows deterministic tests for relative reminder parsing & date dividers
	nowFn func() time.Time
}

// NewState creates a UI projection state hydrated from bridge.Snapshot().
func NewState(bridge CoreBridge) *State {
	sb := NewSidebarManager(UnavailableWebViewBackend{})
	st := &State{
		bridge:             bridge,
		activeBranchRef:    "main",
		activeOverlay:      OverlayNone,
		probedOnOpen:       make(map[string]bool),
		expandedThoughts:   make(map[string]bool),
		expandedToolLists:  make(map[string]bool),
		expandedToolRows:   make(map[string]bool),
		expandedSegments:   make(map[string]bool),
		dismissedReminders: make(map[string]bool),
		addressInput:       model.DefaultAddress,
		personaInput:       persona.DefaultPersona,
		reminderWhenInput:  "+30m",
		sidebar:            sb,
		systemApps:         NewSystemAppHost(sb, bridge),
		chatFollowEnd:      true,
		chatScrollSavedRow: -1,
		deepView:           newDeepViewStore(),
		md: markdown.Options{
			WrapCode: true,
			Reveal: &markdown.Reveal{
				CatchUp: 120 * time.Millisecond,
				Fade:    120 * time.Millisecond,
			},
		},
		nowFn: time.Now,
	}
	if kb, err := NewKanbanApp(KanbanAppOptions{
		AppID:   KanbanAppID,
		Sidebar: st.sidebar,
		State:   st,
		Gateway: detectKanbanGateway(bridge),
		Now:     st.now,
	}); err == nil {
		st.kanban = kb
		var dlvProvider WorkCopyDeliverableProvider
		if p, ok := bridge.(WorkCopyDeliverableProvider); ok {
			dlvProvider = p
		} else if gp, ok := bridge.(interface {
			WorkCopyDeliverableProvider() WorkCopyDeliverableProvider
		}); ok {
			dlvProvider = gp.WorkCopyDeliverableProvider()
		}
		_, _ = NewKanbanDeliverables(kb, KanbanDeliverablesOptions{
			Provider: dlvProvider,
			Now:      st.now,
		})
	}
	st.deepViewSide = NewDeepViewSideAppHost(st, sb)
	st.deepViewPin = NewDeepViewPinHost(st, sb, st.deepViewSide, bridge)
	if bridge != nil {
		st.Hydrate(bridge.Snapshot())
	}
	sb.SetSystemHTMLRenderer(func(appID string, proj ViewSnapshotProjection, boot *SystemViewBootstrap, dark bool) string {
		if kb := st.Kanban(); kb != nil && appID == kb.AppID() {
			return kb.renderFromBootstrap(boot, dark)
		}
		sysProj := st.BuildSystemAppProjection()
		sysProj.Base = proj
		sysProj.ViewBootstrap = boot
		return RenderSystemAppHTML(appID, sysProj, dark)
	})
	return st
}

// NewStateFromSnapshot creates a standalone UI state from a snapshot for
// headless rendering or tests.
func NewStateFromSnapshot(snap model.StateSnapshot, view OverlayKind) *State {
	st := NewState(nil)
	st.Hydrate(snap)
	if view != "" {
		st.SetOverlay(view)
	}
	return st
}

// Sidebar returns the side App container & WebView navigation manager.
func (s *State) Sidebar() *SidebarManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.systemApps == nil {
		s.systemApps = NewSystemAppHost(s.sidebar, s.bridge)
	}
	return s.sidebar
}

// Kanban returns the built-in P2-16 Kanban system WebView App bound to this State.
func (s *State) Kanban() *KanbanApp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kanban
}

// SetKanbanDeliverableProvider wires a P3-04 WorkCopyDeliverableProvider (such as
// embedded *core.Engine) into the desktop Kanban deliverables controller.
func (s *State) SetKanbanDeliverableProvider(provider WorkCopyDeliverableProvider) {
	if kb := s.Kanban(); kb != nil {
		if d := kb.Deliverables(); d != nil {
			d.SetProvider(provider)
		}
	}
}

// SetKanbanGateway wires or replaces the Core action gateway used by the
// built-in Kanban system WebView App (for in-process or custom Core hosts).
func (s *State) SetKanbanGateway(gw KanbanCoreGateway) {
	s.mu.Lock()
	kb := s.kanban
	s.mu.Unlock()
	if kb != nil {
		kb.SetGateway(gw)
	}
}

func (s *State) setKanbanApp(kb *KanbanApp) {
	s.mu.Lock()
	s.kanban = kb
	s.mu.Unlock()
}

// SystemApps returns the built-in system WebView App host coordinating Settings,
// Memory, Schedule, and Board on top of Core's shared ActionBridge (P2-15).
func (s *State) SystemApps() *SystemAppHost {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.systemApps == nil {
		s.systemApps = NewSystemAppHost(s.sidebar, s.bridge)
	}
	return s.systemApps
}

// OpenSystemApp opens one of Dorothy's built-in system WebView Apps (Settings,
// Memory, Schedule, or Board) using sanitized Core state and registers its
// scoped Core capability grant (D86, D105, V2-44).
func (s *State) OpenSystemApp(appID string) (*SideAppSnapshot, error) {
	s.mu.Lock()
	proj := s.sanitizedViewProjectionLocked()
	dark := resolveDarkModePref(s.config.Theme, s.lastSystemDark)
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.systemApps == nil {
		s.systemApps = NewSystemAppHost(s.sidebar, s.bridge)
	}
	sb := s.sidebar
	sysApps := s.systemApps
	kb := s.kanban
	s.mu.Unlock()
	if kb != nil && strings.TrimSpace(appID) == kb.AppID() {
		snap, err := kb.Open(context.Background(), dark)
		if err != nil {
			return nil, err
		}
		if snap != nil && snap.Status != ViewStatusDegraded && snap.ViewID != "" {
			if spec, ok := LookupSystemAppSpec(appID); ok {
				if b, okB := sb.BindingFor(spec.AppID); okB && !b.Revoked {
					_, _ = sysApps.ensureViewGrant(spec, b)
				}
			}
		}
		return snap, nil
	}
	return sysApps.OpenSystemApp(appID, proj, dark)
}

// LastConfigChange returns the most recent Core ConfigChangeMeta observed by
// this client (version, effective timing, source, op_id) for unified feedback (V2-15, V2-42).
func (s *State) LastConfigChange() *model.ConfigChangeMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastConfigChange == nil {
		return nil
	}
	cp := *s.lastConfigChange
	cp.ChangedFields = append([]string(nil), s.lastConfigChange.ChangedFields...)
	return &cp
}

// BuildSystemAppProjection constructs a complete sanitized SystemAppProjection
// for offline HTML rendering of built-in system WebView Apps, populating live
// ConfigView, ConfigHistory, Harnesses, Segments, Triggers, ReflexRules,
// ReflexRuns, and Candidates via read-only Core actions without waking models.
func (s *State) BuildSystemAppProjection() SystemAppProjection {
	s.mu.Lock()
	base := s.sanitizedViewProjectionLocked()
	cfgCopy := model.SanitizeAppConfig(s.config)
	statusCopy := s.status
	segCopy := s.segment
	ags := append([]model.Agreement(nil), s.agreements...)
	cogs := cloneCognitions(s.cognitions)
	rems := append([]model.Reminder(nil), s.reminders...)
	trigs := append([]model.ReminderTrigger(nil), s.reminderTriggers...)
	rules := append([]model.ReflexRule(nil), s.reflexRules...)
	tasks := append([]model.ManagedTask(nil), s.tasks...)
	dream := s.dream
	var lastCh *model.ConfigChangeMeta
	if s.lastConfigChange != nil {
		cp := *s.lastConfigChange
		cp.ChangedFields = append([]string(nil), s.lastConfigChange.ChangedFields...)
		lastCh = &cp
	}
	sysApps := s.systemApps
	bridge := s.bridge
	s.mu.Unlock()

	fallbackCV := model.RedactConfigView(cfgCopy, false, statusCopy.AgentConnected, segCopy.NeedsRotation)
	fallbackCV.Actual = &model.HarnessSelectionView{
		Harness:            statusCopy.ActualHarness,
		Model:              statusCopy.ActualModel,
		Effort:             statusCopy.ActualEffort,
		VerificationStatus: statusCopy.ModelVerificationStatus,
	}
	fallbackCV.WaitingReason = statusCopy.WaitingReason

	out := SystemAppProjection{
		Base:         base,
		ConfigView:   &fallbackCV,
		ConfigFields: model.BuiltinConfigFieldSpecs(),
		Agreements:   ags,
		Cognitions:   cogs,
		Reminders:    rems,
		Triggers:     trigs,
		ReflexRules:  rules,
		Tasks:        tasks,
		LastChange:   lastCh,
		Dream:        dream,
	}
	if sysApps != nil {
		out.Conflicts = sysApps.Conflicts()
	}

	if ab, ok := bridge.(ActionBridge); ok && ab != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		reader := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui_projection"}
		decodeInto := func(data any, dst any) bool {
			if data == nil {
				return false
			}
			raw, err := json.Marshal(data)
			if err != nil {
				return false
			}
			return json.Unmarshal(raw, dst) == nil
		}

		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionConfigGet}); err == nil {
			if cv, okCV := decodeConfigView(resp.Data); okCV {
				out.ConfigView = &cv
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionConfigHistory}); err == nil {
			if revs, okR := decodeConfigRevisions(resp.Data); okR {
				out.ConfigHistory = revs
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionHarnessList}); err == nil {
			var harnesses []model.HarnessSummaryView
			if decodeInto(resp.Data, &harnesses) {
				out.Harnesses = harnesses
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionSegmentList}); err == nil {
			var segResp struct {
				Segments []model.SegmentNode `json:"segments"`
			}
			if decodeInto(resp.Data, &segResp) && len(segResp.Segments) > 0 {
				out.Segments = segResp.Segments
			} else {
				var segs []model.SegmentNode
				if decodeInto(resp.Data, &segs) && len(segs) > 0 {
					out.Segments = segs
				}
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionReminderTriggers}); err == nil {
			var fetchedTrigs []model.ReminderTrigger
			if decodeInto(resp.Data, &fetchedTrigs) {
				out.Triggers = fetchedTrigs
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionReflexList, Params: json.RawMessage(`{"all":true}`)}); err == nil {
			var fetchedRules []model.ReflexRule
			if decodeInto(resp.Data, &fetchedRules) {
				out.ReflexRules = fetchedRules
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionReflexRuns}); err == nil {
			var runs []model.ReflexRuleRun
			if decodeInto(resp.Data, &runs) {
				out.ReflexRuns = runs
			}
		}
		if resp, err := ab.InvokeAction(ctx, reader, model.ActionInvokeRequest{Action: model.ActionReflexCandidateList, Params: json.RawMessage(`{"all":true}`)}); err == nil {
			var cands []model.ReflexCandidate
			if decodeInto(resp.Data, &cands) {
				out.Candidates = cands
			}
		}
	}

	return out
}

// SetWebViewBackend binds the host WebView backend used for side App containers.
func (s *State) SetWebViewBackend(backend WebViewBackend) {
	s.Sidebar().SetBackend(backend)
}

// SetMCPAppHost wires an MCPAppHost so read-only Theme and FontSize changes are
// broadcast to mounted standard MCP Apps (`ui://`) views without reloading them.
func (s *State) SetMCPAppHost(host *MCPAppHost) {
	s.mu.Lock()
	s.mcpApps = host
	app := s.currentAppearanceLocked(s.lastSystemDark)
	s.mu.Unlock()
	if host != nil {
		host.SyncAppearance(app)
	}
}

// SetSystemDark updates the host OS dark-mode signal used when Theme=="system"
// and broadcasts any resolved appearance change to mounted `ui://` MCP Apps.
func (s *State) SetSystemDark(dark bool) {
	s.mu.Lock()
	s.lastSystemDark = dark
	host := s.mcpApps
	app := s.currentAppearanceLocked(dark)
	s.mu.Unlock()
	if host != nil {
		host.SyncAppearance(app)
	}
}

func (s *State) currentAppearanceLocked(systemDark bool) MCPAppHostAppearance {
	return BuildMCPAppHostAppearance(s.config.Theme, systemDark, s.config.FontSize, s.config.FontFamily)
}

// OpenSideApp opens (or switches to) a side App using a sanitized projection of
// the current Core state without exposing global IPC credentials.
func (s *State) OpenSideApp(appID string) (*SideAppSnapshot, error) {
	s.mu.Lock()
	proj := s.sanitizedViewProjectionLocked()
	dark := resolveDarkModePref(s.config.Theme, s.lastSystemDark)
	sb := s.sidebar
	if sb == nil {
		sb = NewSidebarManager(UnavailableWebViewBackend{})
		s.sidebar = sb
	}
	sysApps := s.systemApps
	kb := s.kanban
	s.mu.Unlock()
	if kb != nil && strings.TrimSpace(appID) == kb.AppID() {
		snap, err := kb.Open(context.Background(), dark)
		if err != nil {
			return nil, err
		}
		if sysApps != nil && snap != nil && snap.Status != ViewStatusDegraded && snap.ViewID != "" {
			if spec, ok := LookupSystemAppSpec(appID); ok {
				if b, okB := sb.BindingFor(spec.AppID); okB && !b.Revoked {
					_, _ = sysApps.ensureViewGrant(spec, b)
				}
			}
		}
		return snap, nil
	}
	return sb.OpenApp(appID, proj, dark)
}

// RefreshSideApp refreshes an open side App view without waking the Agent.
func (s *State) RefreshSideApp(appID string) (*SideAppSnapshot, error) {
	s.mu.Lock()
	proj := s.sanitizedViewProjectionLocked()
	dark := resolveDarkModePref(s.config.Theme, s.lastSystemDark)
	sb := s.sidebar
	kb := s.kanban
	s.mu.Unlock()
	if kb != nil && strings.TrimSpace(appID) == kb.AppID() {
		return kb.Refresh(context.Background(), dark)
	}
	if sb == nil {
		return nil, ErrViewNotFound
	}
	return sb.RefreshApp(appID, proj, dark)
}

// BackToChatFromSide returns from the narrow-screen side App view to the main
// conversation while preserving draft, attachments, scroll position, and focus.
func (s *State) BackToChatFromSide() {
	s.mu.Lock()
	s.restoreChatScrollPending = true
	s.restoreComposerFocus = true
	sb := s.sidebar
	s.mu.Unlock()
	if sb != nil {
		sb.BackToChat()
	}
}

// Shutdown releases all host-managed side WebView instances and revokes channels.
func (s *State) Shutdown() {
	s.mu.Lock()
	sysApps := s.systemApps
	dvSide := s.deepViewSide
	sb := s.sidebar
	s.mu.Unlock()
	if dvSide != nil {
		dvSide.RevokeAll()
	}
	if sysApps != nil {
		sysApps.Close()
	}
	if sb != nil {
		sb.CloseAll()
	}
}

// SetWindowControls wires the host window actions for the frameless header bar.
func (s *State) SetWindowControls(ctrl *WindowControls) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.windowControls = ctrl
}

// Hydrate replaces the projected Core state from a full StateSnapshot without
// clobbering client-local drafts, selections, or overlay focus (V2-47, V2-48).
func (s *State) Hydrate(snap model.StateSnapshot) {
	var syncHost *MCPAppHost
	var syncApp MCPAppHostAppearance
	var syncKanban *KanbanApp
	s.mu.Lock()
	if s.staleSnapshotLocked(snap) {
		s.mu.Unlock()
		return
	}
	s.applySnapshotLocked(snap)
	if s.mcpApps != nil {
		syncHost = s.mcpApps
		syncApp = s.currentAppearanceLocked(s.lastSystemDark)
	}
	syncKanban = s.kanban
	s.mu.Unlock()
	if syncHost != nil {
		syncHost.SyncAppearance(syncApp)
	}
	if syncKanban != nil {
		syncKanban.SyncFromSnapshot(snap)
	}
}

// A cached HTTP response or a delayed stream snapshot cannot undo newer
// events. Sequence numbers are only comparable within one Core lifetime.
func (s *State) staleSnapshotLocked(snap model.StateSnapshot) bool {
	return snap.InstanceID != "" && snap.InstanceID == s.instanceID && snap.LastEventSeq < s.lastEventSeq
}

func (s *State) applySnapshotLocked(snap model.StateSnapshot) {
	instanceChanged := snap.InstanceID != "" && s.instanceID != "" && snap.InstanceID != s.instanceID
	// A missed turn_done must not leave the streamed preview below the
	// completed history message. A restart also ends the old stream.
	if instanceChanged || (!snap.Status.Busy && snap.LastEventSeq > s.lastEventSeq) {
		s.abortActiveStreamTurnLocked(false)
		s.clearStreamingStateLocked()
	}
	if snap.InstanceID != "" {
		s.instanceID = snap.InstanceID
	}
	if instanceChanged || snap.LastEventSeq > s.lastEventSeq {
		s.lastEventSeq = snap.LastEventSeq
	}
	s.coreOffline = false
	if strings.HasPrefix(s.errorBanner, "core_offline:") && snap.Status.LastError == "" {
		s.errorBanner = ""
	}
	s.status = snap.Status
	s.agents = cloneDiscoveredAgents(snap.Agents)
	s.messages = append([]model.HistoryMessage(nil), snap.Messages...)
	s.agreements = append([]model.Agreement(nil), snap.Agreements...)
	s.cognitions = cloneCognitions(snap.Cognitions)
	s.reminders = append([]model.Reminder(nil), snap.Reminders...)
	s.reminderTriggers = append([]model.ReminderTrigger(nil), snap.ReminderTriggers...)
	s.dream = snap.Dream
	s.segment = snap.Segment
	s.branches = append([]model.BranchRefState(nil), snap.Branches...)
	s.workspaces = append([]model.Workspace(nil), snap.Workspaces...)
	s.tasks = append([]model.ManagedTask(nil), snap.Tasks...)
	s.pendingNotifications = append([]model.PendingNotification(nil), snap.PendingNotifications...)
	if snap.Status.LastError != "" && s.errorBanner == "" {
		s.errorBanner = snap.Status.LastError
	}
	s.applyConfigLocked(snap.Config)
	if s.pickerAgentID == "" {
		s.pickerAgentID = s.activeAgentIDLocked()
	}
}

func cloneCognitions(in []model.Cognition) []model.Cognition {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.Cognition, len(in))
	for i, c := range in {
		if len(c.History) > 0 {
			c.History = append([]model.CognitionVersion(nil), c.History...)
		}
		out[i] = c
	}
	return out
}

func cloneDiscoveredAgents(in []model.DiscoveredAgent) []model.DiscoveredAgent {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.DiscoveredAgent, len(in))
	for i, a := range in {
		if len(a.Args) > 0 {
			a.Args = append([]string(nil), a.Args...)
		}
		if len(a.Models) > 0 {
			models := make([]model.ModelOption, len(a.Models))
			for j, m := range a.Models {
				if len(m.Efforts) > 0 {
					m.Efforts = append([]string(nil), m.Efforts...)
				}
				models[j] = m
			}
			a.Models = models
		}
		if len(a.Efforts) > 0 {
			a.Efforts = append([]string(nil), a.Efforts...)
		}
		if len(a.Modes) > 0 {
			a.Modes = append([]string(nil), a.Modes...)
		}
		out[i] = a
	}
	return out
}

func effectivePersona(cfg model.AppConfig) string {
	if cfg.Persona == "" {
		return persona.DefaultPersona
	}
	return cfg.Persona
}

// A theme change, harness switch or snapshot must not replace unrelated edits.
// Clean fields follow the incoming config. An explicit save normalizes its own input.
func (s *State) applyConfigLocked(cfg model.AppConfig) {
	prevWS := s.deepViewWorkspaceIDLocked()
	cfg.Address = model.NormalizeAddress(cfg.Address)
	cfg.Persona = model.NormalizePersona(cfg.Persona)
	cfg.FontSize = model.ClampFontSize(cfg.FontSize)
	cfg.FontFamily = strings.TrimSpace(cfg.FontFamily)
	if s.addressInput == model.NormalizeAddress(s.config.Address) {
		s.addressInput = cfg.Address
	}
	if s.personaInput == effectivePersona(s.config) {
		s.personaInput = effectivePersona(cfg)
	}
	if s.magpieURLInput == s.config.Harness.MagpieURL {
		s.magpieURLInput = cfg.Harness.MagpieURL
	}
	s.config = cfg
	nextWS := s.deepViewWorkspaceIDLocked()
	if prevWS != nextWS && s.deepView != nil {
		s.deepView.ReleaseWorkspace(prevWS)
		if s.deepViewSide != nil {
			s.deepViewSide.RevokeWorkspace(prevWS)
		}
	}
}

func (s *State) sendConfigPatch(mut func(*model.AppConfig), enqueue func(model.Command)) {
	next := s.config
	if mut != nil {
		mut(&next)
	}
	s.applyConfigLocked(next)
	updated := s.config
	if enqueue != nil {
		enqueue(model.Command{
			Kind:   model.CmdUpdateConfig,
			Config: &updated,
		})
	}
}

// SystemNotificationsEnabled reports whether native OS notifications are enabled in config.
func (s *State) SystemNotificationsEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config.SystemNotifications
}

// SetThoughtExpanded sets whether a thought block ("__stream__" or msg.ID) is expanded.
func (s *State) SetThoughtExpanded(key string, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expandedThoughts == nil {
		s.expandedThoughts = make(map[string]bool)
	}
	s.expandedThoughts[key] = open
}

// SetToolListExpanded sets whether a tool activity card ("__stream__" or msg.ID) is expanded.
func (s *State) SetToolListExpanded(key string, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expandedToolLists == nil {
		s.expandedToolLists = make(map[string]bool)
	}
	s.expandedToolLists[key] = open
}

// SetToolRowExpanded sets whether a tool row's detail block is expanded.
func (s *State) SetToolRowExpanded(rowKey string, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expandedToolRows == nil {
		s.expandedToolRows = make(map[string]bool)
	}
	s.expandedToolRows[rowKey] = open
}

// SetSegmentExpanded sets whether a segment divider's metadata row is expanded.
func (s *State) SetSegmentExpanded(segKey string, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expandedSegments == nil {
		s.expandedSegments = make(map[string]bool)
	}
	s.expandedSegments[segKey] = open
}

func (s *State) clearStreamingStateLocked() {
	if s.activeStreamAborted && s.activeStreamTurnID != "" && s.deepView != nil {
		s.deepView.AbortStreamTurn(s.activeStreamWorkspace, s.activeStreamSegment, s.activeStreamTurnID)
		s.activeStreamTurnID = ""
		s.activeStreamAborted = false
	}
	s.streamTextBuffer.Reset()
	s.streamThoughtBuffer.Reset()
	s.StreamingText = ""
	s.StreamingThought = ""
	s.StreamingThoughtStartedAt = time.Time{}
	s.StreamingThoughtEndedAt = time.Time{}
	s.StreamingPlan = nil
	s.StreamingTools = nil
	s.ActiveToolTitle = ""
	s.activeToolSteps = nil
	s.streamingActive = false
	delete(s.expandedThoughts, streamDisclosureKey)
	delete(s.expandedToolLists, streamDisclosureKey)
	for k := range s.expandedToolRows {
		if strings.HasPrefix(k, streamDisclosureKey+":") {
			delete(s.expandedToolRows, k)
		}
	}
}

func (s *State) deepViewWorkspaceIDLocked() string {
	ws := strings.TrimSpace(s.selectedWorkspaceID)
	if ws == "" {
		ws = strings.TrimSpace(s.config.WorkspaceDir)
	}
	return normalizeDeepViewKeyPart(ws, "default")
}

func (s *State) deepViewSegmentIDLocked(override string) string {
	seg := strings.TrimSpace(override)
	if seg == "" {
		seg = strings.TrimSpace(s.segment.SegmentID)
	}
	if seg == "" {
		seg = strings.TrimSpace(s.status.SegmentID)
	}
	return normalizeDeepViewKeyPart(seg, "default")
}

func (s *State) deepViewMessageKeyLocked(msg model.HistoryMessage) string {
	if strings.TrimSpace(msg.ID) != "" {
		return msg.ID
	}
	return fmt.Sprintf("dot-%d", msg.Timestamp.UnixNano())
}

func (s *State) ensureActiveStreamTurnLocked() string {
	if s.activeStreamTurnID != "" {
		return s.activeStreamTurnID
	}
	if s.pendingMigrationTurnID != "" {
		if s.deepView != nil {
			s.deepView.AbortStreamTurn(s.pendingMigrationWorkspace, s.pendingMigrationSegment, s.pendingMigrationTurnID)
		}
		s.pendingMigrationTurnID = ""
		s.pendingMigrationWorkspace = ""
		s.pendingMigrationSegment = ""
	}
	s.streamTurnSeq++
	s.activeStreamTurnID = fmt.Sprintf("turn-%d", s.streamTurnSeq)
	s.activeStreamWorkspace = s.deepViewWorkspaceIDLocked()
	s.activeStreamSegment = s.deepViewSegmentIDLocked("")
	s.activeStreamAborted = false
	return s.activeStreamTurnID
}

func (s *State) abortActiveStreamTurnLocked(keepVisible bool) {
	if s.deepView != nil {
		if s.activeStreamTurnID != "" {
			if keepVisible {
				s.deepView.MarkStreamTurnAborted(s.activeStreamWorkspace, s.activeStreamSegment, s.activeStreamTurnID)
				s.activeStreamAborted = true
			} else {
				s.deepView.AbortStreamTurn(s.activeStreamWorkspace, s.activeStreamSegment, s.activeStreamTurnID)
				s.activeStreamTurnID = ""
				s.activeStreamAborted = false
			}
		}
		if s.pendingMigrationTurnID != "" {
			s.deepView.AbortStreamTurn(s.pendingMigrationWorkspace, s.pendingMigrationSegment, s.pendingMigrationTurnID)
			s.pendingMigrationTurnID = ""
			s.pendingMigrationWorkspace = ""
			s.pendingMigrationSegment = ""
		}
	} else {
		if !keepVisible {
			s.activeStreamTurnID = ""
			s.activeStreamAborted = false
		}
		s.pendingMigrationTurnID = ""
		s.pendingMigrationWorkspace = ""
		s.pendingMigrationSegment = ""
	}
}

func (s *State) applyDeepViewDraftProposalLocked(prop DeepViewDraftProposal) {
	text := strings.TrimSpace(prop.Text)
	if text == "" {
		return
	}
	if strings.TrimSpace(s.chatInput) == "" {
		s.chatInput = text
		s.pendingDeepViewDraft = nil
		return
	}
	cp := prop
	cp.Text = text
	s.pendingDeepViewDraft = &cp
}

// ApplyDeepViewDraftProposal stages or fills a DeepUI card draft snippet while
// protecting any existing composer draft from silent overwrite (GV-02).
func (s *State) ApplyDeepViewDraftProposal(prop DeepViewDraftProposal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyDeepViewDraftProposalLocked(prop)
}

// PendingDeepViewDraft returns a copy of any pending DeepUI draft proposal
// waiting for owner append/replace confirmation.
func (s *State) PendingDeepViewDraft() *DeepViewDraftProposal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingDeepViewDraft == nil {
		return nil
	}
	cp := *s.pendingDeepViewDraft
	return &cp
}

// AppendPendingDeepViewDraft appends the pending DeepUI draft proposal to the
// existing composer draft without clobbering user input or auto-sending.
func (s *State) AppendPendingDeepViewDraft() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingDeepViewDraft == nil {
		return false
	}
	snippet := strings.TrimSpace(s.pendingDeepViewDraft.Text)
	s.pendingDeepViewDraft = nil
	if snippet == "" {
		return false
	}
	if strings.TrimSpace(s.chatInput) == "" {
		s.chatInput = snippet
	} else {
		s.chatInput = strings.TrimRight(s.chatInput, "\n") + "\n" + snippet
	}
	return true
}

// ReplacePendingDeepViewDraft replaces the composer draft with the pending
// DeepUI draft proposal only on explicit owner confirmation.
func (s *State) ReplacePendingDeepViewDraft() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingDeepViewDraft == nil {
		return false
	}
	snippet := strings.TrimSpace(s.pendingDeepViewDraft.Text)
	s.pendingDeepViewDraft = nil
	if snippet == "" {
		return false
	}
	s.chatInput = snippet
	return true
}

// DismissPendingDeepViewDraft discards any pending DeepUI draft proposal,
// leaving the existing composer draft untouched.
func (s *State) DismissPendingDeepViewDraft() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingDeepViewDraft = nil
}

// DeepViewSide returns the GV-03 expanded DeepUI side App host.
func (s *State) DeepViewSide() *DeepViewSideAppHost {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.deepViewSide == nil {
		s.deepViewSide = NewDeepViewSideAppHost(s, s.sidebar)
	}
	return s.deepViewSide
}

// DeepViewPin returns the GV-05 durable pinned GeneratedView host coordinator.
func (s *State) DeepViewPin() *DeepViewPinHost {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.deepViewSide == nil {
		s.deepViewSide = NewDeepViewSideAppHost(s, s.sidebar)
	}
	if s.deepViewPin == nil {
		s.deepViewPin = NewDeepViewPinHost(s, s.sidebar, s.deepViewSide, s.bridge)
	}
	return s.deepViewPin
}

func (s *State) resolvedDarkLocked() bool {
	if strings.EqualFold(strings.TrimSpace(s.config.Theme), "dark") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(s.config.Theme), "light") {
		return false
	}
	return s.lastSystemDark
}

// ExpandDeepViewCard expands an inline finalized DeepUI card into the SAME
// interactive side WebView App without executing any new business query (GV-03).
func (s *State) ExpandDeepViewCard(cardKey string) (*SideAppSnapshot, error) {
	s.mu.Lock()
	dark := s.resolvedDarkLocked()
	if s.sidebar == nil {
		s.sidebar = NewSidebarManager(UnavailableWebViewBackend{})
	}
	if s.deepViewSide == nil {
		s.deepViewSide = NewDeepViewSideAppHost(s, s.sidebar)
	}
	host := s.deepViewSide
	s.mu.Unlock()
	return host.ExpandCard(cardKey, dark)
}

// AttachDeepViewSnapshot binds an immutable GV-01 factual ResultSnapshot onto a
// rendered DeepUI card so both native UI and expanded side App share exact
// GeneratedViewID, SnapshotID, ObservedAt, Coverage, and row ObjectRefs.
func (s *State) AttachDeepViewSnapshot(cardKey string, snap model.GeneratedViewResultSnapshot, presentationRev int64, fieldMappings []model.FieldMapping) bool {
	s.mu.Lock()
	ok := s.deepView != nil && s.deepView.AttachSnapshot(cardKey, snap, presentationRev, fieldMappings)
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	s.mu.Unlock()
	if ok && host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return ok
}

// DeepViewCardExpansionStatus verifies whether cardKey is currently expanded as
// the live active side panel by checking SidebarSnapshot.ActivePanel +
// GeneratedViewID + SnapshotID.
func (s *State) DeepViewCardExpansionStatus(cardKey string) DeepViewExpansionStatus {
	sbSnap := s.Sidebar().Snapshot()
	wide := s.Sidebar().WideLayoutMode()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deepView == nil {
		return DeepViewExpansionStatus{}
	}
	return BuildDeepViewExpansionStatus(s.deepView.cards[cardKey], sbSnap.ActivePanel, wide)
}

// ComputeDeepViewCardProjection returns the shared Go-side computed projection
// for cardKey (zero queries, zero model wakes) for parity checks and CLI output.
func (s *State) ComputeDeepViewCardProjection(cardKey string) (DeepViewComputedProjection, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deepView == nil {
		return DeepViewComputedProjection{}, false
	}
	card := s.deepView.cards[cardKey]
	if card == nil {
		return DeepViewComputedProjection{}, false
	}
	return ComputeDeepViewProjection(card, s.resolvedDarkLocked(), model.ClampFontSize(s.config.FontSize), chatFontLabel(s.config.FontFamily)), true
}

// SetDeepViewControlValue updates a control value on cardKey from native UI and
// pushes an in-place sync to any expanded side WebView App.
func (s *State) SetDeepViewControlValue(cardKey, controlID string, val model.ProjectedValue) error {
	s.mu.Lock()
	if s.deepView == nil || s.deepView.cards[cardKey] == nil {
		s.mu.Unlock()
		return ErrDeepViewNotFound
	}
	err := applyValidatedControlMessage(s.deepView.cards[cardKey], controlID, &val)
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return nil
}

// SetDeepViewTableFilter updates a table's local filter on cardKey and syncs to
// any expanded side WebView App without executing queries.
func (s *State) SetDeepViewTableFilter(cardKey, tableID, colKey, query string) error {
	s.mu.Lock()
	if s.deepView == nil || s.deepView.cards[cardKey] == nil {
		s.mu.Unlock()
		return ErrDeepViewNotFound
	}
	err := applyValidatedTableFilter(s.deepView.cards[cardKey], tableID, colKey, query)
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return nil
}

// SetDeepViewTableSort updates a table's local sort on cardKey and syncs to any
// expanded side WebView App without executing queries.
func (s *State) SetDeepViewTableSort(cardKey, tableID, colKey string, asc bool) error {
	s.mu.Lock()
	if s.deepView == nil || s.deepView.cards[cardKey] == nil {
		s.mu.Unlock()
		return ErrDeepViewNotFound
	}
	err := applyValidatedTableSort(s.deepView.cards[cardKey], tableID, colKey, nil, &asc)
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return nil
}

// SelectDeepViewTableRow selects (or clears) a table row on cardKey and syncs
// both the side WebView App and sidebar selection without executing queries.
func (s *State) SelectDeepViewTableRow(cardKey, tableID, rowID string, clear bool) error {
	s.mu.Lock()
	if s.deepView == nil || s.deepView.cards[cardKey] == nil {
		s.mu.Unlock()
		return ErrDeepViewNotFound
	}
	card := s.deepView.cards[cardKey]
	ref, cleared, err := applyValidatedRowSelect(card, tableID, rowID, nil, clear, nil, false)
	gvID := card.effectiveGeneratedViewID()
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	sb := s.sidebar
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if sb != nil {
		appID := DeepViewSideAppID(gvID)
		if cleared {
			sb.ClearPanelSelection(appID)
		} else if ref != nil {
			_, _ = sb.SetPanelSelection(appID, ref.RowID, ref.Summary, ref.RowID)
		}
	}
	if host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return nil
}

// ApplyDeepViewPresentationRevision updates the card's presentation layout
// revision and syncs the side WebView in-place while keeping the factual
// ResultSnapshot and historical messages completely immutable (D167, GV-03).
func (s *State) ApplyDeepViewPresentationRevision(cardKey, newSrc string, nextRev int64) bool {
	s.mu.Lock()
	ok := s.deepView != nil && s.deepView.ApplyPresentationRevision(cardKey, newSrc, nextRev)
	dark := s.resolvedDarkLocked()
	host := s.deepViewSide
	s.mu.Unlock()
	if ok && host != nil {
		host.SyncCardToSideView(cardKey, dark)
	}
	return ok
}

// DeepViewCardSnapshot returns a read-only copy of one DeepUI card's local state.
func (s *State) DeepViewCardSnapshot(cardKey string) (DeepViewCardSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deepView == nil {
		return DeepViewCardSnapshot{}, false
	}
	return s.deepView.Snapshot(cardKey)
}

// DeepViewSourceKeyForMessage builds the canonical GV-01 source key for one
// DeepUI block inside a finalized history message under the current workspace.
func (s *State) DeepViewSourceKeyForMessage(msgID, segID string, blockIndex int) model.GeneratedViewSourceKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	if blockIndex < 0 {
		blockIndex = 0
	}
	return model.GeneratedViewSourceKey{
		WorkspaceID: s.deepViewWorkspaceIDLocked(),
		SegmentID:   s.deepViewSegmentIDLocked(segID),
		MessageID:   normalizeDeepViewKeyPart(msgID, "msg"),
		BlockID:     fmt.Sprintf("dv-%d", blockIndex),
	}
}

// ActiveStreamTurnID returns the host-assigned TurnID of the active streaming turn.
func (s *State) ActiveStreamTurnID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeStreamTurnID
}

func (s *State) eventTimeLocked(ts time.Time) time.Time {
	if !ts.IsZero() {
		return ts
	}
	return s.now()
}

func (s *State) upsertStreamingToolLocked(turn model.TurnEvent, ts time.Time) {
	stepID := strings.TrimSpace(turn.ToolCallID)
	if stepID == "" {
		if turn.Type == model.TurnEventToolUpdate && len(s.StreamingTools) > 0 {
			stepID = s.StreamingTools[len(s.StreamingTools)-1].ID
		} else {
			stepID = fmt.Sprintf("tool-%d", len(s.StreamingTools)+1)
		}
	}
	idx := -1
	for i := range s.StreamingTools {
		if s.StreamingTools[i].ID == stepID {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.StreamingTools = append(s.StreamingTools, model.ToolStep{
			ID:        stepID,
			StartedAt: ts,
		})
		idx = len(s.StreamingTools) - 1
	}
	step := &s.StreamingTools[idx]
	if turn.ToolTitle != "" {
		step.Title = turn.ToolTitle
	}
	if turn.ToolKind != "" {
		step.Kind = turn.ToolKind
	}
	if turn.ToolStatus != "" {
		step.Status = turn.ToolStatus
	}
	if turn.ToolInput != "" {
		step.Input = turn.ToolInput
	}
	if turn.ToolOutput != "" {
		step.Output = turn.ToolOutput
	}
	if isTerminalToolStatus(step.Status) && step.FinishedAt.IsZero() {
		step.FinishedAt = ts
	}
}

// A same-instance reconnect can be completely idle. Clear the local
// transport warning without inventing a business event or moving the cursor.
const eventCoreReconnected model.EventKind = "core_reconnected"

// ApplyEvent applies a single Core event to the UI projection. It deduplicates
// already-processed cursor sequence numbers (V2-47), notifies SystemAppHost for
// echo deduplication, and pushes live re-rendered HTML into affected mounted
// system WebViews without clobbering drafts or waking the Agent.
func (s *State) ApplyEvent(ev model.Event) bool {
	var syncHost *MCPAppHost
	var syncApp MCPAppHostAppearance
	var syncKanban *KanbanApp
	s.mu.Lock()
	needsHydrate, sysApps := s.applyEventLocked(ev, &syncHost, &syncApp, &syncKanban)
	sb := s.sidebar
	s.mu.Unlock()
	if syncHost != nil {
		syncHost.SyncAppearance(syncApp)
	}
	if syncKanban != nil {
		if ev.Kind == model.EventSnapshot && ev.Snapshot != nil {
			syncKanban.SyncFromSnapshot(*ev.Snapshot)
		} else {
			syncKanban.ApplyEvent(ev)
		}
	}
	if sysApps != nil {
		out := sysApps.HandleCoreEvent(ev)
		if !out.EchoSkipped && len(out.ViewsRefreshed) > 0 && sb != nil {
			// Always exclude SystemAppBoardID from SystemAppHost's RefreshOpenSystemViews
			// so live ChannelToken from SystemViewBootstrap is never injected into Kanban JS
			// and board updates stay single-source via KanbanApp.
			kanbanID := SystemAppBoardID
			if syncKanban != nil {
				kanbanID = syncKanban.AppID()
			}
			filtered := make([]string, 0, len(out.ViewsRefreshed))
			for _, id := range out.ViewsRefreshed {
				if id != SystemAppBoardID && id != kanbanID {
					filtered = append(filtered, id)
				}
			}
			if len(filtered) > 0 {
				// Build the task and reminder projection only for a mounted
				// system view that actually needs fresh content.
				s.mu.Lock()
				proj := s.sanitizedViewProjectionLocked()
				dark := resolveDarkModePref(s.config.Theme, s.lastSystemDark)
				s.mu.Unlock()
				sb.RefreshOpenSystemViews(filtered, proj, dark)
			}
		}
	}
	return needsHydrate
}

func (s *State) applyEventLocked(ev model.Event, syncHost **MCPAppHost, syncApp *MCPAppHostAppearance, syncKanban **KanbanApp) (bool, *SystemAppHost) {
	if ev.Kind != model.EventSnapshot && ev.Seq > 0 {
		if ev.InstanceID == "" || s.instanceID == "" || ev.InstanceID == s.instanceID {
			if ev.Seq <= s.lastEventSeq {
				return false, nil
			}
			s.lastEventSeq = ev.Seq
		}
	}
	if ev.InstanceID != "" && s.instanceID == "" {
		s.instanceID = ev.InstanceID
	}

	switch ev.Kind {
	case eventCoreReconnected:
		s.coreOffline = false
		if strings.HasPrefix(s.errorBanner, "core_offline:") {
			s.errorBanner = ""
		}
		return false, nil
	case model.EventSnapshot:
		if ev.Snapshot != nil {
			if s.staleSnapshotLocked(*ev.Snapshot) {
				return false, nil
			}
			s.applySnapshotLocked(*ev.Snapshot)
			if s.mcpApps != nil {
				*syncHost = s.mcpApps
				*syncApp = s.currentAppearanceLocked(s.lastSystemDark)
			}
			*syncKanban = s.kanban
		} else {
			return true, s.systemApps
		}

	case model.EventMessageAdded:
		if ev.Message != nil {
			msg := *ev.Message
			s.upsertMessageLocked(msg)
			if msg.Speaker == model.SpeakerDot {
				if s.deepView != nil {
					turnID := s.activeStreamTurnID
					turnWS := s.activeStreamWorkspace
					turnSeg := s.activeStreamSegment
					if turnID == "" && s.pendingMigrationTurnID != "" {
						turnID = s.pendingMigrationTurnID
						turnWS = s.pendingMigrationWorkspace
						turnSeg = s.pendingMigrationSegment
					}
					if turnID != "" {
						msgKey := s.deepViewMessageKeyLocked(msg)
						finalSeg := s.deepViewSegmentIDLocked(msg.SegmentID)
						s.deepView.MigrateStreamTurnToMessage(turnWS, turnSeg, turnID, finalSeg, msgKey, msg.Text, s.eventTimeLocked(ev.Timestamp))
					}
				}
				s.activeStreamTurnID = ""
				s.activeStreamAborted = false
				s.pendingMigrationTurnID = ""
				s.pendingMigrationWorkspace = ""
				s.pendingMigrationSegment = ""
				s.clearStreamingStateLocked()
				if msg.SegmentID != "" {
					*syncKanban = s.kanban
				}
			}
			if msg.Kind == model.MessageKindError {
				s.abortActiveStreamTurnLocked(false)
				s.clearStreamingStateLocked()
			}
			if msg.Speaker == model.SpeakerMaster {
				s.dismissedWelcome = true
			}
			if msg.Kind == model.MessageKindReminder && s.reminderBanner != "" && strings.TrimSpace(s.reminderBanner) == strings.TrimSpace(msg.Text) {
				s.reminderBanner = ""
			}
		}

	case model.EventTurnDelta:
		if ev.Turn != nil {
			ts := s.eventTimeLocked(ev.Timestamp)
			switch ev.Turn.Type {
			case model.TurnEventTextDelta:
				s.ensureActiveStreamTurnLocked()
				s.streamTextBuffer.WriteString(ev.Turn.Text)
				s.StreamingText = s.streamTextBuffer.String()
				s.streamingActive = true
			case model.TurnEventThoughtDelta:
				s.ensureActiveStreamTurnLocked()
				if s.StreamingThoughtStartedAt.IsZero() {
					s.StreamingThoughtStartedAt = ts
				}
				s.StreamingThoughtEndedAt = ts
				s.streamThoughtBuffer.WriteString(ev.Turn.Text)
				s.StreamingThought = s.streamThoughtBuffer.String()
				s.streamingActive = true
			case model.TurnEventError:
				if ev.Turn.Text != "" {
					s.errorBanner = ev.Turn.Text
				}
				s.abortActiveStreamTurnLocked(s.StreamingText != "")
				s.streamingActive = false
				s.ActiveToolTitle = ""
			case model.TurnEventTurnDone:
				if isAbortedStopReason(ev.Turn.StopReason) {
					s.abortActiveStreamTurnLocked(s.StreamingText != "")
				} else if s.activeStreamTurnID != "" && s.deepView != nil {
					s.deepView.MarkStreamTurnClosing(s.activeStreamWorkspace, s.activeStreamSegment, s.activeStreamTurnID)
				}
				s.streamingActive = false
				s.ActiveToolTitle = ""
			}
		}

	case model.EventTurnPlan:
		if ev.Turn != nil {
			if len(ev.Turn.Plan) > 0 {
				s.ensureActiveStreamTurnLocked()
				s.StreamingPlan = append([]model.PlanEntry(nil), ev.Turn.Plan...)
				s.streamingActive = true
			} else {
				s.StreamingPlan = nil
			}
		}

	case model.EventTurnTool:
		if ev.Turn != nil {
			ts := s.eventTimeLocked(ev.Timestamp)
			s.upsertStreamingToolLocked(*ev.Turn, ts)
			if isTerminalToolStatus(ev.Turn.ToolStatus) {
				s.ActiveToolTitle = ""
			} else {
				s.ensureActiveStreamTurnLocked()
				step := humanizeToolActivity(ev.Turn.ToolTitle, ev.Turn.ToolKind)
				s.ActiveToolTitle = step
				if step != "" && (len(s.activeToolSteps) == 0 || s.activeToolSteps[len(s.activeToolSteps)-1] != step) {
					s.activeToolSteps = append(s.activeToolSteps, step)
				}
				s.streamingActive = true
			}
		}

	case model.EventTurnDone:
		if ev.Turn != nil && isAbortedStopReason(ev.Turn.StopReason) {
			s.abortActiveStreamTurnLocked(false)
		} else if s.activeStreamTurnID != "" {
			s.pendingMigrationTurnID = s.activeStreamTurnID
			s.pendingMigrationWorkspace = s.activeStreamWorkspace
			s.pendingMigrationSegment = s.activeStreamSegment
			if s.deepView != nil {
				s.deepView.MarkStreamTurnClosing(s.pendingMigrationWorkspace, s.pendingMigrationSegment, s.pendingMigrationTurnID)
			}
			s.activeStreamTurnID = ""
		}
		s.clearStreamingStateLocked()

	case model.EventStatusChanged:
		if ev.Status != nil {
			s.status = *ev.Status
			s.coreOffline = false
			if strings.HasPrefix(s.errorBanner, "core_offline:") && s.status.LastError == "" {
				s.errorBanner = ""
			}
			if !s.status.Busy && s.StreamingText == "" {
				s.ActiveToolTitle = ""
				s.streamingActive = false
			}
			if s.status.LastError != "" {
				s.errorBanner = s.status.LastError
			}
		}

	case model.EventMemoryChanged:
		if ev.Snapshot != nil {
			s.agreements = append([]model.Agreement(nil), ev.Snapshot.Agreements...)
			s.cognitions = cloneCognitions(ev.Snapshot.Cognitions)
			s.dream = ev.Snapshot.Dream
			if ev.Snapshot.Segment.SegmentID != "" {
				s.segment = ev.Snapshot.Segment
			}
		} else {
			return true, s.systemApps
		}

	case model.EventReminderChanged:
		if ev.Snapshot != nil {
			s.reminders = append([]model.Reminder(nil), ev.Snapshot.Reminders...)
		} else if ev.Reminder != nil {
			s.upsertReminderLocked(*ev.Reminder)
		} else {
			return true, s.systemApps
		}

	case model.EventReminderNotification:
		if ev.Reminder != nil {
			s.upsertReminderLocked(*ev.Reminder)
			s.reminderBanner = ev.Reminder.Text
			if !ev.Timestamp.IsZero() {
				s.reminderBannerAt = ev.Timestamp
			} else {
				s.reminderBannerAt = s.now()
			}
		}

	case model.EventReflexRuleChanged:
		if ev.ReflexRule != nil {
			s.upsertReflexRuleLocked(*ev.ReflexRule)
		}

	case model.EventConfigChanged:
		if ev.ConfigChange != nil {
			cp := *ev.ConfigChange
			cp.ChangedFields = append([]string(nil), ev.ConfigChange.ChangedFields...)
			s.lastConfigChange = &cp
		}
		if ev.Config != nil {
			s.applyConfigLocked(*ev.Config)
			if s.mcpApps != nil {
				*syncHost = s.mcpApps
				*syncApp = s.currentAppearanceLocked(s.lastSystemDark)
			}
		} else {
			return true, s.systemApps
		}

	case model.EventAgentsUpdated:
		if ev.Agents != nil {
			s.agents = cloneDiscoveredAgents(ev.Agents)
		} else {
			return true, s.systemApps
		}

	case model.EventBranchHeadChanged:
		if ev.BranchChange != nil {
			bc := *ev.BranchChange
			s.upsertBranchChangeLocked(bc, ev.Timestamp)
			activeBranch := s.activeBranchRef
			if activeBranch == "" {
				activeBranch = "main"
			}
			if bc.BranchRef == activeBranch {
				s.segment.SegmentID = bc.NewSegmentID
			}
			*syncKanban = s.kanban
		}

	case model.EventWorkspaceChanged:
		if ev.Workspace != nil {
			s.upsertWorkspaceLocked(*ev.Workspace)
		}

	case model.EventTaskChanged:
		if ev.Task != nil {
			s.upsertTaskLocked(*ev.Task)
			*syncKanban = s.kanban
		}

	case model.EventSegmentChanged, model.EventSegmentControlChanged, model.EventSegmentSteered:
		if ev.Segment != nil {
			*syncKanban = s.kanban
		}

	case model.EventNotificationPending:
		if ev.PendingNotification != nil {
			s.upsertNotificationLocked(*ev.PendingNotification)
		}

	case model.EventError:
		if ev.Error != "" {
			s.errorBanner = ev.Error
			if strings.HasPrefix(ev.Error, "core_offline:") {
				s.coreOffline = true
				// Transport loss need not abort the current model turn. The
				// stream may resume at its previous cursor on the same Core.
				return false, s.systemApps
			}
		}
		if s.streamingActive || s.activeStreamTurnID != "" || s.pendingMigrationTurnID != "" {
			s.abortActiveStreamTurnLocked(s.StreamingText != "")
		}
	}

	return false, s.systemApps
}

func (s *State) upsertReflexRuleLocked(rule model.ReflexRule) {
	for i := range s.reflexRules {
		if s.reflexRules[i].ID == rule.ID {
			s.reflexRules[i] = rule
			return
		}
	}
	s.reflexRules = append(s.reflexRules, rule)
}

func (s *State) upsertBranchChangeLocked(bc model.BranchHeadChange, ts time.Time) {
	for i := range s.branches {
		if s.branches[i].Ref == bc.BranchRef {
			s.branches[i].HeadSegmentID = bc.NewSegmentID
			s.branches[i].RefVersion = bc.RefVersion
			if bc.WorkspaceID != "" {
				s.branches[i].WorkspaceID = bc.WorkspaceID
			}
			if bc.BackgroundSegmentID != "" {
				found := false
				for _, bg := range s.branches[i].BackgroundSegments {
					if bg == bc.BackgroundSegmentID {
						found = true
						break
					}
				}
				if !found {
					s.branches[i].BackgroundSegments = append(s.branches[i].BackgroundSegments, bc.BackgroundSegmentID)
				}
			}
			s.branches[i].UpdatedAt = ts
			return
		}
	}
	br := model.BranchRefState{
		Ref:           bc.BranchRef,
		HeadSegmentID: bc.NewSegmentID,
		RefVersion:    bc.RefVersion,
		WorkspaceID:   bc.WorkspaceID,
		UpdatedAt:     ts,
	}
	if bc.BackgroundSegmentID != "" {
		br.BackgroundSegments = []string{bc.BackgroundSegmentID}
	}
	s.branches = append(s.branches, br)
}

func (s *State) upsertWorkspaceLocked(ws model.Workspace) {
	for i := range s.workspaces {
		if s.workspaces[i].ID == ws.ID {
			s.workspaces[i] = ws
			return
		}
	}
	s.workspaces = append(s.workspaces, ws)
}

func (s *State) upsertTaskLocked(t model.ManagedTask) {
	for i := range s.tasks {
		if s.tasks[i].ID == t.ID {
			s.tasks[i] = t
			return
		}
	}
	s.tasks = append(s.tasks, t)
}

func (s *State) upsertNotificationLocked(n model.PendingNotification) {
	for i := range s.pendingNotifications {
		if s.pendingNotifications[i].ID == n.ID {
			s.pendingNotifications[i] = n
			return
		}
	}
	s.pendingNotifications = append(s.pendingNotifications, n)
}

func (s *State) upsertMessageLocked(msg model.HistoryMessage) {
	if msg.ID != "" {
		for i := range s.messages {
			if s.messages[i].ID == msg.ID {
				s.messages[i] = msg
				return
			}
		}
	}
	s.messages = append(s.messages, msg)
}

func (s *State) upsertReminderLocked(rem model.Reminder) {
	if rem.ID != "" {
		for i := range s.reminders {
			if s.reminders[i].ID == rem.ID {
				s.reminders[i] = rem
				return
			}
		}
	}
	s.reminders = append(s.reminders, rem)
}

// --- Client-local draft, selection, branch, and cursor accessors (V2-47, V2-48) ---

func (s *State) SetChatDraft(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chatInput = text
}

func (s *State) ChatDraft() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chatInput
}

func (s *State) SetLocalSelection(sel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localSelection = sel
}

func (s *State) LocalSelection() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localSelection
}

func (s *State) SetActiveBranch(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(ref) == "" {
		ref = "main"
	}
	s.activeBranchRef = strings.TrimSpace(ref)
}

func (s *State) ActiveBranch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeBranchRef == "" {
		return "main"
	}
	return s.activeBranchRef
}

func (s *State) SetSelectedWorkspace(wsID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prevWS := s.deepViewWorkspaceIDLocked()
	s.selectedWorkspaceID = strings.TrimSpace(wsID)
	nextWS := s.deepViewWorkspaceIDLocked()
	if prevWS != nextWS && s.deepView != nil {
		s.deepView.ReleaseWorkspace(prevWS)
		if s.deepViewSide != nil {
			s.deepViewSide.RevokeWorkspace(prevWS)
		}
	}
}

func (s *State) SelectedWorkspace() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectedWorkspaceID
}

func (s *State) LastEventSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEventSeq
}

func (s *State) CoreOffline() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.coreOffline
}

func (s *State) ErrorBanner() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errorBanner
}

func (s *State) Messages() []model.HistoryMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.HistoryMessage(nil), s.messages...)
}

func (s *State) Tasks() []model.ManagedTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.ManagedTask(nil), s.tasks...)
}

func (s *State) Workspaces() []model.Workspace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Workspace(nil), s.workspaces...)
}

func (s *State) Branches() []model.BranchRefState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.BranchRefState(nil), s.branches...)
}

func (s *State) PendingNotifications() []model.PendingNotification {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.PendingNotification(nil), s.pendingNotifications...)
}

func (s *State) SegmentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.segment.SegmentID
}

// SetTab switches the active overlay sheet (TabChat closes any open sheet).
func (s *State) SetTab(tab Tab) {
	s.SetOverlay(tab)
}

// SelectedTab returns the active overlay sheet or TabChat when none is open.
func (s *State) SelectedTab() Tab {
	return s.ActiveOverlay()
}

// SetOverlay opens the given modal sheet or closes all sheets when OverlayNone.
func (s *State) SetOverlay(kind OverlayKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kind == "" {
		kind = OverlayNone
	}
	if kind == OverlayAgentPicker {
		s.openPickerLocked(nil)
		return
	}
	s.activeOverlay = kind
}

func (s *State) openPickerLocked(enqueue func(model.Command)) {
	if s.activeOverlay != OverlayAgentPicker {
		s.pickerOrigin = s.activeOverlay
	}
	s.activeOverlay = OverlayAgentPicker
	s.pickerAgentID = s.activeAgentIDLocked()
	s.pickerModelQuery = ""
	s.pickerEffortDraft = strings.TrimSpace(s.config.Harness.Effort)
	s.pickerShowAddCustom = false
	s.customFormError = ""
	if enqueue != nil {
		s.triggerLazyProbeLocked(s.pickerAgentID, enqueue)
	}
}

func (s *State) closePickerLocked() {
	s.activeOverlay = s.pickerOrigin
	s.pickerShowAddCustom = false
}

// ActiveOverlay returns the currently open modal overlay sheet.
func (s *State) ActiveOverlay() OverlayKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeOverlay == "" {
		return OverlayNone
	}
	return s.activeOverlay
}

// SetMemorySubTab selects 0 (约定) or 1 (认知) inside the Memory sheet.
func (s *State) SetMemorySubTab(idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx < 0 || idx > 1 {
		idx = 0
	}
	s.memorySubTab = idx
}

// SetExpandedCognition sets or clears the cognition ID whose version history is expanded.
// When a non-empty ID is set, the Memory sheet also focuses the 认知 sub-tab so the
// expanded history is visible immediately.
func (s *State) SetExpandedCognition(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expandedCognitionID = id
	if id != "" {
		s.memorySubTab = 1
	}
}

// SetSettingsPersonaOpen controls whether the collapsible Persona editor in Settings is expanded.
func (s *State) SetSettingsPersonaOpen(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settingsPersonaOpen = open
}

// SetSettingsAdvancedOpen controls whether the collapsed Advanced section in Settings is expanded.
func (s *State) SetSettingsAdvancedOpen(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settingsAdvanced = open
}

// DismissError clears the inline error banner.
func (s *State) DismissError() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errorBanner = ""
}

// DismissReminderBanner clears the inline reminder notification banner.
func (s *State) DismissReminderBanner() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reminderBanner = ""
}

func (s *State) sendCommands(cmds []model.Command) {
	if len(cmds) == 0 {
		return
	}
	s.mu.Lock()
	bridge := s.bridge
	s.mu.Unlock()
	if bridge == nil {
		return
	}
	for _, cmd := range cmds {
		if err := bridge.Send(cmd); err != nil {
			s.mu.Lock()
			s.errorBanner = fmt.Sprintf("操作未能完成：%v", err)
			s.mu.Unlock()
		}
	}
}

func (s *State) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// --- Agent catalog & display helpers ---

func (s *State) activeAgentIDLocked() string {
	if id := strings.TrimSpace(string(s.config.Harness.Kind)); id != "" {
		return id
	}
	if id := strings.TrimSpace(string(s.status.Harness)); id != "" {
		return id
	}
	return string(model.HarnessClaude)
}

func (s *State) findAgentLocked(id string) (model.DiscoveredAgent, bool) {
	needle := strings.TrimSpace(id)
	for _, a := range s.agents {
		if strings.EqualFold(a.ID, needle) {
			return a, true
		}
	}
	return model.DiscoveredAgent{}, false
}

func (s *State) installedAgentsLocked() []model.DiscoveredAgent {
	var out []model.DiscoveredAgent
	for _, a := range s.agents {
		if a.Installed {
			out = append(out, a)
		}
	}
	return out
}

func (s *State) uninstalledAgentsLocked() []model.DiscoveredAgent {
	var out []model.DiscoveredAgent
	for _, a := range s.agents {
		if !a.Installed {
			out = append(out, a)
		}
	}
	return out
}

func (s *State) activeAgentInstalledLocked() bool {
	if len(s.agents) == 0 || len(s.config.Harness.Command) > 0 {
		return true
	}
	agent, ok := s.findAgentLocked(s.activeAgentIDLocked())
	if !ok {
		return false
	}
	return agent.Installed
}

func (s *State) activeAgentDisplayNameLocked() string {
	id := s.activeAgentIDLocked()
	if agent, ok := s.findAgentLocked(id); ok && strings.TrimSpace(agent.Name) != "" {
		return agent.Name
	}
	return shortAgentFallbackName(id)
}

func (s *State) currentAgentChipPartsLocked() (agentName, modelName string) {
	agentID := s.activeAgentIDLocked()
	agentName = compactAgentName(s.activeAgentDisplayNameLocked())
	rawModel := strings.TrimSpace(s.config.Harness.Model)
	if rawModel == "" && strings.EqualFold(agentID, string(s.status.Harness)) {
		rawModel = strings.TrimSpace(s.status.Model)
	}
	if rawModel != "" && !strings.EqualFold(rawModel, defaultModelID) {
		modelName = s.displayModelNameLocked(agentID, rawModel)
	}
	return agentName, modelName
}

func (s *State) displayModelNameLocked(agentID, rawModel string) string {
	rawModel = strings.TrimSpace(rawModel)
	if rawModel == "" || strings.EqualFold(rawModel, defaultModelID) {
		return "CLI 默认"
	}
	if ag, ok := s.findAgentLocked(agentID); ok {
		for _, opt := range ag.Models {
			if strings.EqualFold(strings.TrimSpace(opt.ID), rawModel) {
				info := formatModelOption(opt, ag.Name)
				label := info.Title
				for _, b := range info.Badges {
					if b == "深度思考" {
						label += " · 思考"
						break
					}
				}
				return truncateRunes(label, 24)
			}
		}
	}
	return compactModelName(rawModel)
}

// AddAttachments appends one or more local file, image, or folder paths to the
// composer attachment list, deduplicating by cleaned path. Safe to call from
// async native file-dialog goroutines.
func (s *State) AddAttachments(paths []string, forcedKind attachmentKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addAttachmentsLocked(paths, forcedKind)
}

func (s *State) addAttachmentsLocked(paths []string, forcedKind attachmentKind) {
	if len(paths) == 0 {
		return
	}
	existing := make(map[string]bool, len(s.attachments))
	for _, att := range s.attachments {
		if att.Kind != attachExternal && att.Path != "" {
			existing[strings.ToLower(att.Path)] = true
		}
	}
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		p = filepath.Clean(p)
		key := strings.ToLower(p)
		if existing[key] {
			continue
		}
		kind := forcedKind
		if kind == "" {
			kind = classifyAttachmentPath(p)
		}
		existing[key] = true
		s.attachments = append(s.attachments, ComposerAttachment{
			Path: p,
			Kind: kind,
		})
	}
}

// AddExternalAttachment stages an external App material snippet in the composer
// draft with provenance metadata. Staging NEVER sends a message or wakes the Agent (V2-25).
func (s *State) AddExternalAttachment(att ComposerAttachment) (ComposerAttachment, error) {
	origin, ok := NormalizeOrigin(att.SourceOrigin)
	if !ok || strings.HasPrefix(origin, "dorothy-app://") {
		return ComposerAttachment{}, fmt.Errorf("%w: invalid external attachment origin %q", ErrViewOriginMismatch, att.SourceOrigin)
	}
	content := strings.TrimSpace(att.Content)
	preview := strings.TrimSpace(att.Preview)
	if content == "" && preview == "" {
		return ComposerAttachment{}, errors.New("external attachment requires non-empty content or preview")
	}
	if len(content) > DefaultBridgeMaxRequestBytes {
		return ComposerAttachment{}, fmt.Errorf("external attachment content (%d bytes) exceeds %d byte limit", len(content), DefaultBridgeMaxRequestBytes)
	}
	if content == "" {
		content = preview
	}
	if preview == "" {
		preview = truncateRunes(content, 160)
	}
	title := strings.TrimSpace(att.Title)
	if title == "" {
		title = strings.TrimSpace(att.ObjectRef)
	}
	if title == "" {
		title = strings.TrimSpace(att.AppID)
	}
	if title == "" {
		title = origin
	}
	id := strings.TrimSpace(att.ID)
	if id == "" {
		id = fmt.Sprintf("ext-%s-%d", generateChannelToken()[:12], time.Now().UnixNano())
	}
	now := att.AttachedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	clean := ComposerAttachment{
		ID:           id,
		Kind:         attachExternal,
		Title:        truncateRunes(title, 96),
		Preview:      truncateRunes(preview, 240),
		Content:      content,
		SourceOrigin: origin,
		ViewID:       strings.TrimSpace(att.ViewID),
		AppID:        strings.TrimSpace(att.AppID),
		ObjectRef:    strings.TrimSpace(att.ObjectRef),
		AttachedAt:   now,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.attachments {
		if s.attachments[i].Kind == attachExternal && s.attachments[i].ID == clean.ID {
			if s.attachments[i].ViewID != clean.ViewID || s.attachments[i].SourceOrigin != clean.SourceOrigin {
				return ComposerAttachment{}, fmt.Errorf("%w: external attachment id %q belongs to another view", ErrViewActionForbidden, clean.ID)
			}
			s.attachments[i] = clean
			return clean, nil
		}
	}
	s.attachments = append(s.attachments, clean)
	return clean, nil
}

// RemoveAttachmentByID removes a staged attachment (external or local) from the
// composer draft without sending a message or waking the Agent (V2-25).
func (s *State) RemoveAttachmentByID(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeAttachmentByIDLocked(id)
}

func (s *State) removeAttachmentByIDLocked(id string) bool {
	target := strings.TrimSpace(id)
	if target == "" || len(s.attachments) == 0 {
		return false
	}
	removed := false
	out := s.attachments[:0]
	for _, att := range s.attachments {
		if (att.ID != "" && att.ID == target) || (att.Path != "" && att.Path == target) {
			removed = true
			continue
		}
		out = append(out, att)
	}
	s.attachments = out
	return removed
}

// Attachments returns a snapshot copy of currently staged composer attachments.
func (s *State) Attachments() []ComposerAttachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ComposerAttachment, len(s.attachments))
	copy(out, s.attachments)
	return out
}

type desktopComposerPlan struct {
	cmd          model.Command
	hasCmd       bool
	directCancel bool
	kanban       *KanbanApp
	frozenRef    *KanbanTaskRef
	cancelReason string
}

func isKanbanDirectCancelIntent(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	// Questions (e.g. "取消这个任务？", "cancel this task?") must never trigger direct cancellation.
	if strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "？") {
		return false
	}
	norm := strings.ToLower(strings.TrimRight(trimmed, "。.!！"))
	switch norm {
	case "/cancel",
		"取消", "取消任务", "取消这个任务", "取消当前任务", "取消选中任务", "取消该任务", "取消它",
		"停止这个任务", "停止当前任务", "终止这个任务", "终止当前任务",
		"cancel", "cancel task", "cancel this task", "cancel selected task", "cancel current task", "cancel it":
		return true
	}
	return false
}

// prepareDesktopSubmit freezes any active Kanban card selection at submit time
// (V2-20, V2-23) and routes explicit cancellation of the selected Kanban task
// onto Core's immediate control path (V2-16) instead of queueing behind a busy
// model turn. Must be called without holding s.mu.
func (s *State) prepareDesktopSubmit(text string) desktopComposerPlan {
	trimmed := strings.TrimSpace(text)

	s.mu.Lock()
	if s.activeOverlay != OverlayNone {
		s.mu.Unlock()
		return desktopComposerPlan{}
	}
	kb := s.kanban
	sb := s.sidebar
	hasAttachments := len(s.attachments) > 0
	reqID := fmt.Sprintf("desktop-submit-%d", s.now().UnixNano())
	s.mu.Unlock()

	var (
		kanbanRefTag string
		frozenCancel *KanbanTaskRef
	)
	if kb != nil && sb != nil && trimmed != "" {
		sbSnap := sb.Snapshot()
		if sbSnap.ActiveAppID == kb.AppID() {
			dlv := kb.Deliverables()
			if !hasAttachments && sbSnap.PendingDraftQuote == nil && kb.SelectedTaskID() != "" && isKanbanDirectCancelIntent(trimmed) {
				if ref, err := kb.FreezeSelectedTaskRef(reqID); err == nil && ref != nil {
					frozenCancel = ref
				}
			} else if sbSnap.PendingDraftQuote == nil && dlv != nil && dlv.IsDeliverablesSubViewActive() && dlv.ActiveDiffSessionID() != "" {
				if diffRef, err := dlv.FreezeDiffRef(reqID, dlv.ActiveDiffSessionID(), "", ""); err == nil && diffRef != nil {
					if qCtx, qErr := dlv.ResolveDiffQuestion(diffRef.RequestID, trimmed); qErr == nil && qCtx.Ref != nil {
						kanbanRefTag = qCtx.Ref.LightweightSummary()
					}
					dlv.ReleaseDiffRef(diffRef.RequestID)
				}
			} else if sbSnap.PendingDraftQuote == nil && kb.SelectedTaskID() != "" {
				if ref, err := kb.FreezeSelectedTaskRef(reqID); err == nil && ref != nil {
					if qCtx, qErr := kb.ResolveQueryRef(ref.RequestID); qErr == nil && qCtx.Ref != nil {
						kanbanRefTag = qCtx.Ref.LightweightSummary()
					}
					kb.ReleaseQueryRef(ref.RequestID)
				}
			}
		}
	}

	if frozenCancel != nil {
		s.mu.Lock()
		if s.activeOverlay != OverlayNone {
			s.mu.Unlock()
			kb.ReleaseQueryRef(frozenCancel.RequestID)
			return desktopComposerPlan{}
		}
		s.chatInput = ""
		s.pendingDeepViewDraft = nil
		s.dismissedWelcome = true
		s.mu.Unlock()
		return desktopComposerPlan{
			directCancel: true,
			kanban:       kb,
			frozenRef:    frozenCancel,
			cancelReason: trimmed,
		}
	}

	s.mu.Lock()
	cmd, ok := s.takeMessageLocked(text)
	s.mu.Unlock()
	if !ok {
		return desktopComposerPlan{}
	}
	if kanbanRefTag != "" {
		if strings.TrimSpace(cmd.Text) != "" {
			cmd.Text = kanbanRefTag + "\n\n" + cmd.Text
		} else {
			cmd.Text = kanbanRefTag
		}
	}
	return desktopComposerPlan{
		cmd:    cmd,
		hasCmd: true,
	}
}

func (s *State) executeDesktopSubmit(text string, asyncCancel bool) bool {
	plan := s.prepareDesktopSubmit(text)
	if plan.directCancel && plan.kanban != nil && plan.frozenRef != nil {
		runCancel := func() {
			defer plan.kanban.ReleaseQueryRef(plan.frozenRef.RequestID)
			if _, err := plan.kanban.CancelTaskFromChat(context.Background(), plan.frozenRef, plan.cancelReason); err != nil {
				s.mu.Lock()
				s.errorBanner = err.Error()
				ctrl := s.windowControls
				s.mu.Unlock()
				if ctrl != nil && ctrl.Invalidate != nil {
					ctrl.Invalidate()
				}
			}
		}
		if asyncCancel {
			go runCancel()
		} else {
			runCancel()
		}
		return true
	}
	if plan.hasCmd {
		s.sendCommands([]model.Command{plan.cmd})
		return true
	}
	return false
}

// SubmitComposerDraft submits the current composer draft (and any staged attachments,
// side-view quotes, or active Kanban selected-card reference) through the desktop
// submission path. Direct cancellation of a selected Kanban task executes immediately
// on Core's managed control path without queueing behind a busy model turn (V2-16, V2-20, V2-23).
func (s *State) SubmitComposerDraft(text string) (model.Command, bool, error) {
	plan := s.prepareDesktopSubmit(text)
	if plan.directCancel && plan.kanban != nil && plan.frozenRef != nil {
		defer plan.kanban.ReleaseQueryRef(plan.frozenRef.RequestID)
		if _, err := plan.kanban.CancelTaskFromChat(context.Background(), plan.frozenRef, plan.cancelReason); err != nil {
			return model.Command{}, true, err
		}
		return model.Command{}, true, nil
	}
	if !plan.hasCmd {
		return model.Command{}, false, nil
	}
	s.mu.Lock()
	bridge := s.bridge
	s.mu.Unlock()
	if bridge != nil {
		if err := bridge.Send(plan.cmd); err != nil {
			return plan.cmd, false, err
		}
	}
	return plan.cmd, true, nil
}

func (s *State) removeAttachmentLocked(path string) {
	if len(s.attachments) == 0 {
		return
	}
	out := s.attachments[:0]
	for _, att := range s.attachments {
		if att.Path != path {
			out = append(out, att)
		}
	}
	s.attachments = out
}

func (s *State) composeOutgoingMessageLocked(text string) string {
	trimmed := strings.TrimSpace(text)
	if len(s.attachments) == 0 {
		return trimmed
	}
	var localAtts []ComposerAttachment
	var extAtts []ComposerAttachment
	for _, att := range s.attachments {
		if att.Kind == attachExternal {
			extAtts = append(extAtts, att)
		} else {
			localAtts = append(localAtts, att)
		}
	}

	var b strings.Builder
	if trimmed != "" {
		b.WriteString(trimmed)
	}
	if len(localAtts) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n[已附路径，请用工具自行读取]\n")
		} else {
			b.WriteString("请查看以下路径：\n")
		}
		for _, att := range localAtts {
			label := "文件"
			switch att.Kind {
			case attachImage:
				label = "图片"
			case attachFolder:
				label = "文件夹"
			}
			b.WriteString("- ")
			b.WriteString(label)
			b.WriteString(": ")
			b.WriteString(att.Path)
			b.WriteByte('\n')
		}
	}
	if len(extAtts) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("[已附外部页面材料 · 保留外部来源]\n")
		for _, att := range extAtts {
			src := "external-app:" + att.SourceOrigin
			if att.AppID != "" {
				src += "/" + att.AppID
			}
			if att.ObjectRef != "" {
				src += "#" + att.ObjectRef
			}
			header := fmt.Sprintf("标题: %s\n来源: %s", att.Title, att.SourceOrigin)
			if att.ObjectRef != "" {
				header += fmt.Sprintf("\n对象: %s", att.ObjectRef)
			}
			body := header + "\n\n" + att.Content
			b.WriteString(persona.WrapExternalContent(src, body))
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func classifyAttachmentPath(path string) attachmentKind {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return attachFolder
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg", ".ico", ".avif", ".heic":
		return attachImage
	default:
		return attachFile
	}
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen || maxLen <= 1 {
		return s
	}
	return string(r[:maxLen-1]) + "…"
}

func agentMonogram(name, id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "opencode":
		return "OC"
	case "claude":
		return "CC"
	case "codex":
		return "CX"
	case "gemini":
		return "GM"
	case "kimi":
		return "KM"
	case "agy":
		return "AG"
	case "cursor":
		return "CR"
	case "copilot":
		return "CP"
	case "minimax":
		return "MM"
	}
	words := strings.Fields(strings.TrimSpace(name))
	if len(words) >= 2 {
		r1 := []rune(words[0])
		r2 := []rune(words[1])
		if len(r1) > 0 && len(r2) > 0 {
			return strings.ToUpper(string([]rune{r1[0], r2[0]}))
		}
	}
	src := strings.TrimSpace(name)
	if src == "" {
		src = strings.TrimSpace(id)
	}
	runes := []rune(src)
	if len(runes) == 0 {
		return "AI"
	}
	if len(runes) == 1 || runes[0] > 127 {
		return strings.ToUpper(string(runes[:1]))
	}
	return strings.ToUpper(string(runes[:2]))
}

func shortAgentFallbackName(id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex CLI"
	case "opencode":
		return "OpenCode"
	case "gemini":
		return "Gemini CLI"
	case "kimi":
		return "Kimi CLI"
	case "agy":
		return "Antigravity"
	case "cursor":
		return "Cursor CLI"
	case "copilot":
		return "Copilot"
	case "minimax":
		return "MiniMax Code"
	case "custom":
		return "自定义 ACP"
	default:
		if id == "" {
			return "Claude"
		}
		return id
	}
}

func compactAgentName(name string) string {
	n := strings.TrimSpace(name)
	n = strings.TrimSuffix(n, " Code")
	n = strings.TrimSuffix(n, " CLI")
	if n == "" {
		return "Agent"
	}
	return n
}

func compactModelName(modelSlug string) string {
	raw := strings.TrimSpace(modelSlug)
	if raw == "" || strings.EqualFold(raw, defaultModelID) {
		return "CLI 默认"
	}
	info := formatModelOption(model.ModelOption{ID: raw}, "")
	m := info.Title
	for _, prefix := range []string{"claude-", "openai-", "anthropic-", "google-"} {
		if strings.HasPrefix(strings.ToLower(m), prefix) && len(m) > len(prefix) {
			m = m[len(prefix):]
			break
		}
	}
	for _, b := range info.Badges {
		if b == "深度思考" {
			m += " · 思考"
			break
		}
	}
	return truncateRunes(m, 24)
}

func canonicalEfforts(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, okI := effortOrderIndex[strings.ToLower(out[i])]
		rj, okJ := effortOrderIndex[strings.ToLower(out[j])]
		if okI && okJ {
			return ri < rj
		}
		if okI != okJ {
			return okI
		}
		return false
	})
	return out
}

func effortLabelZH(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "off":
		return "关闭"
	case "minimal", "min":
		return "极简"
	case "low":
		return "低"
	case "medium", "med", "normal":
		return "中"
	case "high":
		return "高"
	case "xhigh", "very_high":
		return "极高"
	case "max":
		return "最强"
	default:
		return effort
	}
}

func normalizedAgentModels(agent model.DiscoveredAgent) []model.ModelOption {
	out := []model.ModelOption{
		{ID: defaultModelID, Name: "CLI 默认"},
	}
	seen := map[string]bool{defaultModelID: true}
	for _, m := range agent.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[strings.ToLower(id)] {
			continue
		}
		seen[strings.ToLower(id)] = true
		if strings.TrimSpace(m.Name) == "" {
			m.Name = id
		}
		out = append(out, m)
	}
	return out
}

func effortsForAgentModel(agent model.DiscoveredAgent, selectedModelID string) []string {
	for _, m := range agent.Models {
		if strings.EqualFold(strings.TrimSpace(m.ID), strings.TrimSpace(selectedModelID)) && len(m.Efforts) > 0 {
			return canonicalEfforts(m.Efforts)
		}
	}
	if len(agent.Efforts) > 0 {
		return canonicalEfforts(agent.Efforts)
	}
	return nil
}

// effortsForConcreteModel returns the CLI-configured reasoning efforts only
// after a concrete model (not CLI default) is selected.
func effortsForConcreteModel(agent model.DiscoveredAgent, selectedModelID string) []string {
	sel := strings.TrimSpace(selectedModelID)
	if sel == "" || strings.EqualFold(sel, defaultModelID) {
		return nil
	}
	return effortsForAgentModel(agent, sel)
}

func (s *State) triggerLazyProbeLocked(agentID string, enqueue func(model.Command)) {
	agent, ok := s.findAgentLocked(agentID)
	if !ok || !agent.Installed || agent.Probed || agent.Probing {
		return
	}
	key := strings.ToLower(agent.ID)
	if s.probedOnOpen == nil {
		s.probedOnOpen = make(map[string]bool)
	}
	if s.probedOnOpen[key] {
		return
	}
	s.probedOnOpen[key] = true
	enqueue(model.Command{
		Kind:     model.CmdProbeAgent,
		TargetID: agent.ID,
	})
}

func slugifyAgentID(name, cmd string) string {
	base := strings.ToLower(strings.TrimSpace(name))
	if base == "" {
		base = strings.ToLower(strings.TrimSpace(cmd))
	}
	slug := slugSanitizeRe.ReplaceAllString(base, "-")
	slug = strings.Trim(slug, "-_")
	if slug == "" {
		return "custom-acp"
	}
	return slug
}

// --- Human-friendly activity & date helpers ---

func humanizeToolActivity(title, kind string) string {
	combined := strings.ToLower(strings.TrimSpace(title + " " + kind))
	switch {
	case strings.Contains(combined, "browser") || strings.Contains(combined, "playwright") || strings.Contains(combined, "navigate") || strings.Contains(combined, "网页") || strings.Contains(combined, "web"):
		return "正在查看网页…"
	case strings.Contains(combined, "memory") || strings.Contains(combined, "agreement") || strings.Contains(combined, "cognition") || strings.Contains(combined, "history") || strings.Contains(combined, "记忆"):
		return "正在查阅记忆…"
	case strings.Contains(combined, "reminder") || strings.Contains(combined, "提醒") || strings.Contains(combined, "日程"):
		return "正在核对提醒…"
	case strings.Contains(combined, "search") || strings.Contains(combined, "grep") || strings.Contains(combined, "find") || strings.Contains(combined, "查询"):
		return "正在查找资料…"
	case strings.Contains(combined, "read") || strings.Contains(combined, "file") || strings.Contains(combined, "edit") || strings.Contains(combined, "write"):
		return "正在查看文件…"
	case strings.Contains(combined, "bash") || strings.Contains(combined, "shell") || strings.Contains(combined, "exec") || strings.Contains(combined, "terminal"):
		return "正在处理操作…"
	}

	// If title is already natural Chinese (contains CJK runes and no raw underscore/JSON syntax), show it cleanly.
	clean := strings.TrimSpace(title)
	if clean != "" && containsCJK(clean) && !strings.ContainsAny(clean, "_{}[]") {
		if !strings.HasSuffix(clean, "…") && !strings.HasSuffix(clean, "...") {
			clean += "…"
		}
		return clean
	}
	return "正在处理…"
}

func containsCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

func weekdayZH(w time.Weekday) string {
	switch w {
	case time.Sunday:
		return "周日"
	case time.Monday:
		return "周一"
	case time.Tuesday:
		return "周二"
	case time.Wednesday:
		return "周三"
	case time.Thursday:
		return "周四"
	case time.Friday:
		return "周五"
	case time.Saturday:
		return "周六"
	default:
		return ""
	}
}

func formatDateDivider(ts, now time.Time) string {
	if ts.IsZero() {
		return ""
	}
	local := ts.Local()
	cur := now.Local()
	ly, lm, ld := local.Date()
	cy, cm, cd := cur.Date()
	mdw := fmt.Sprintf("%d月%d日 %s", int(lm), ld, weekdayZH(local.Weekday()))
	if ly == cy && lm == cm && ld == cd {
		return "今天 · " + mdw
	}
	yest := cur.AddDate(0, 0, -1)
	yy, ym, yd := yest.Date()
	if ly == yy && lm == ym && ld == yd {
		return "昨天 · " + mdw
	}
	if ly == cy {
		return mdw
	}
	return fmt.Sprintf("%d年%d月%d日", ly, int(lm), ld)
}

func sameLocalDay(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() && b.IsZero()
	}
	ay, am, ad := a.Local().Date()
	by, bm, bd := b.Local().Date()
	return ay == by && am == bm && ad == bd
}

// --- Reminder schedule parsing ---

// parseReminderSchedule parses relative offsets (+30s, +30m, +1h, +2d),
// natural Chinese day-time phrases (明天 09:00, 今天 18:00),
// absolute timestamps (RFC3339, YYYY-MM-DD HH:MM[:SS], HH:MM), or 5-field cron expressions.
func parseReminderSchedule(raw string, now time.Time) (*time.Time, string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, "", fmt.Errorf("请输入时间，例如 +30m 或 明天 09:00")
	}

	if strings.HasPrefix(strings.ToLower(text), "cron:") {
		expr := strings.TrimSpace(text[5:])
		if len(strings.Fields(expr)) != 5 {
			return nil, "", fmt.Errorf("Cron 表达式需要 5 段（例如 0 9 * * *）")
		}
		return nil, expr, nil
	}
	if fields := strings.Fields(text); len(fields) == 5 {
		return nil, strings.Join(fields, " "), nil
	} else if len(fields) == 2 {
		switch strings.ToLower(fields[0]) {
		case "daily", "weekdays", "every":
			return nil, strings.ToLower(fields[0]) + " " + fields[1], nil
		case "每天":
			return nil, "daily " + fields[1], nil
		case "工作日":
			return nil, "weekdays " + fields[1], nil
		}
	}

	loc := now.Location()

	// Natural Chinese "明天 HH:MM" / "今天 HH:MM"
	for _, prefix := range []struct {
		word      string
		dayOffset int
	}{
		{"今天", 0},
		{"明天", 1},
		{"后天", 2},
	} {
		if strings.HasPrefix(text, prefix.word) {
			rest := strings.TrimSpace(strings.TrimPrefix(text, prefix.word))
			for _, layout := range []string{"15:04:05", "15:04"} {
				if tod, err := time.ParseInLocation(layout, rest, loc); err == nil {
					base := now.AddDate(0, 0, prefix.dayOffset)
					candidate := time.Date(base.Year(), base.Month(), base.Day(), tod.Hour(), tod.Minute(), tod.Second(), 0, loc)
					return &candidate, "", nil
				}
			}
		}
	}

	// Relative days (e.g. +1d / 2d)
	if m := relDaysRe.FindStringSubmatch(strings.ToLower(text)); len(m) == 2 {
		days, err := strconv.Atoi(m[1])
		if err == nil && days > 0 {
			fireAt := now.Add(time.Duration(days) * 24 * time.Hour)
			return &fireAt, "", nil
		}
	}

	// Relative Go duration (+30s, +30m, 1h30m)
	durStr := strings.TrimPrefix(text, "+")
	if d, err := time.ParseDuration(durStr); err == nil {
		if d <= 0 {
			return nil, "", fmt.Errorf("相对时间必须大于 0")
		}
		fireAt := now.Add(d)
		return &fireAt, "", nil
	}

	// RFC3339
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return &t, "", nil
	}

	// Local date-time layouts
	layouts := []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, text, loc); err == nil {
			return &t, "", nil
		}
	}

	// Time-of-day (HH:MM or HH:MM:SS)
	for _, layout := range []string{"15:04:05", "15:04"} {
		if tod, err := time.ParseInLocation(layout, text, loc); err == nil {
			candidate := time.Date(now.Year(), now.Month(), now.Day(), tod.Hour(), tod.Minute(), tod.Second(), 0, loc)
			if !candidate.After(now) {
				candidate = candidate.Add(24 * time.Hour)
			}
			return &candidate, "", nil
		}
	}

	return nil, "", fmt.Errorf("无法识别时间 %q（支持 +30m、明天 09:00 或 5 段 Cron）", text)
}

func formatLocalTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("01-02 15:04")
}

func formatMonthDayTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	local := t.Local()
	return fmt.Sprintf("%d月%d日 %s", int(local.Month()), local.Day(), local.Format("15:04"))
}

func formatReminderTimeParts(rem model.Reminder, now time.Time) (hh, dd string) {
	if rem.CronExpr != "" {
		return "周期", rem.CronExpr
	}
	if rem.FireAt.IsZero() {
		return "—", ""
	}
	local := rem.FireAt.Local()
	cur := now.Local()
	hh = local.Format("15:04")
	switch {
	case sameLocalDay(local, cur):
		dd = "今天"
	case sameLocalDay(local, cur.AddDate(0, 0, 1)):
		dd = "明天"
	case local.Year() == cur.Year():
		dd = fmt.Sprintf("%d月%d日 %s", int(local.Month()), local.Day(), weekdayZH(local.Weekday()))
	default:
		dd = local.Format("2006-01-02")
	}
	return hh, dd
}

func formatReminderStatusLine(rem model.Reminder, now time.Time) string {
	switch rem.Status {
	case model.ReminderActive:
		if rem.CronExpr != "" {
			return "周期提醒"
		}
		if rem.FireAt.IsZero() {
			return "进行中"
		}
		d := rem.FireAt.Sub(now)
		switch {
		case d <= 0:
			return "即将提醒"
		case d < time.Minute:
			return "1 分钟内"
		case d < time.Hour:
			return fmt.Sprintf("%d 分钟后", int(d.Minutes()))
		case d < 24*time.Hour:
			return fmt.Sprintf("%d 小时后", int(d.Hours()))
		default:
			return fmt.Sprintf("%d 天后", int(d.Hours()/24))
		}
	case model.ReminderPaused:
		return "已暂停"
	case model.ReminderFired:
		return "已提醒"
	case model.ReminderCancelled:
		return "已取消"
	default:
		return rem.Status.NaturalZH()
	}
}
