package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"

	"dorothy/internal/model"
)

const (
	// KanbanAppID is the built-in system WebView App ID for the P2-16 Task Kanban
	// connected to authoritative P2-10 task/attempt/segment facts (Issue #18, D78).
	// Aligned with PR #69's canonical built-in system board identity ("system-board").
	KanbanAppID     = "system-board"
	KanbanAppOrigin = "dorothy-app://system-board"

	maxKanbanAuditEntries = 256
)

// Sentinel errors returned by KanbanApp and its managed action/reference paths.
var (
	ErrKanbanGatewayUnavailable = errors.New("kanban: core action gateway is not configured")
	ErrKanbanViewNotOpen        = errors.New("kanban: view is not currently open")
	ErrKanbanNoSelection        = errors.New("kanban: no task card is currently selected")
	ErrKanbanRefNotFound        = errors.New("kanban: frozen task reference not found")
	ErrKanbanRefExpired         = errors.New("kanban: task reference expired or view changed")
	ErrKanbanRefReleased        = errors.New("kanban: temporary task reference already released")
	ErrKanbanStaleVersion       = errors.New("kanban: stale task or control version conflict")
	ErrKanbanStaleReceipt       = errors.New("kanban: stale or out-of-order receipt rejected")
	ErrKanbanActionNotAllowed   = errors.New("kanban: action not permitted for current task state")
	ErrKanbanTaskNotFound       = errors.New("kanban: task not found")
)

// KanbanDisplayPhase distinguishes live UI card presentation phases without
// inventing a second task state machine (D78, V2-13, V2-20, V2-61).
// Specifically:
//   - KanbanPhaseCancelling ("正在请求取消") is strictly separated from KanbanPhaseCancelled ("已取消").
//   - KanbanPhaseSteeringInterrupt ("打断转向中") is strictly separated from task cancellation.
type KanbanDisplayPhase string

const (
	KanbanPhasePending           KanbanDisplayPhase = "pending"
	KanbanPhaseInProgress        KanbanDisplayPhase = "in_progress"
	KanbanPhaseSteeringInterrupt KanbanDisplayPhase = "steering_interrupt"
	KanbanPhaseCancelling        KanbanDisplayPhase = "cancelling"
	KanbanPhaseNeedsVerification KanbanDisplayPhase = "needs_verification"
	KanbanPhaseWaitingJudge      KanbanDisplayPhase = "waiting_judge"
	KanbanPhaseBlocked           KanbanDisplayPhase = "blocked"
	KanbanPhaseFailed            KanbanDisplayPhase = "failed"
	KanbanPhaseCompleted         KanbanDisplayPhase = "completed"
	KanbanPhaseCancelled         KanbanDisplayPhase = "cancelled"
)

// LabelZH returns the natural Chinese status label shown on Kanban cards.
func (p KanbanDisplayPhase) LabelZH() string {
	switch p {
	case KanbanPhasePending:
		return "排队中"
	case KanbanPhaseInProgress:
		return "进行中"
	case KanbanPhaseSteeringInterrupt:
		return "打断转向中"
	case KanbanPhaseCancelling:
		return "正在请求取消"
	case KanbanPhaseNeedsVerification:
		return "待核对"
	case KanbanPhaseWaitingJudge:
		return "等待桃乐丝判断"
	case KanbanPhaseBlocked:
		return "阻塞"
	case KanbanPhaseFailed:
		return "已失败"
	case KanbanPhaseCompleted:
		return "已完成"
	case KanbanPhaseCancelled:
		return "已取消"
	default:
		return string(p)
	}
}

// KanbanEventClass classifies UI/control interactions for V2-16 accounting so
// local typing, view/document saves, agreement revisions, immediate control
// actions, and explicit model wakes are strictly separated.
type KanbanEventClass string

const (
	KanbanEventLocalUI     KanbanEventClass = "local_ui"
	KanbanEventStateSync   KanbanEventClass = "state_sync"
	KanbanEventNextTurn    KanbanEventClass = "next_turn_perception"
	KanbanEventControlFast KanbanEventClass = "immediate_control"
	KanbanEventModelWake   KanbanEventClass = "model_wake"
)

// KanbanActionError preserves structured Core domain errors (version_conflict,
// task_already_completed, takeover_active, etc.) across in-process and HTTP IPC gateways.
type KanbanActionError struct {
	Status  int
	Code    string
	Message string
	Details any
}

func (e *KanbanActionError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
	}
	return fmt.Sprintf("(%d): %s", e.Status, e.Message)
}

// KanbanCoreGateway is the narrow serializable action boundary through which
// KanbanApp reads authoritative Core facts and submits managed actions (D32, D78).
type KanbanCoreGateway interface {
	InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error)
}

// KanbanExternalRefresher is an optional extension implemented by gateways that
// support invoking Core's read-only external workflow query directly.
type KanbanExternalRefresher interface {
	RefreshExternalTask(ctx context.Context, caller model.CallerIdentity, taskID string) (model.ManagedTask, error)
}

// RemoteKanbanGateway invokes Core's unified POST /v1/actions/invoke HTTP IPC
// endpoint through an existing *RemoteBridge without modifying remote_bridge.go.
// If ScopedToken is set, requests authenticate with that scoped bearer token so
// server-side AuthRegistry.ReverifyCaller enforces least-privilege view grants;
// otherwise requests use the RemoteBridge's authenticated owner/CLI token.
type RemoteKanbanGateway struct {
	bridge      *RemoteBridge
	scopedToken string
	reqSeq      atomic.Uint64
}

// NewRemoteKanbanGateway creates a KanbanCoreGateway backed by RemoteBridge HTTP IPC.
func NewRemoteKanbanGateway(bridge *RemoteBridge) *RemoteKanbanGateway {
	return &RemoteKanbanGateway{bridge: bridge}
}

// NewScopedRemoteKanbanGateway creates a RemoteKanbanGateway authenticating with
// an explicit Core-issued scoped bearer token (e.g., CallerAppView view_* grant).
func NewScopedRemoteKanbanGateway(bridge *RemoteBridge, scopedToken string) *RemoteKanbanGateway {
	return &RemoteKanbanGateway{
		bridge:      bridge,
		scopedToken: strings.TrimSpace(scopedToken),
	}
}

// allowedKanbanCoreActions is the strict fail-closed allowlist of Core actions
// that KanbanApp / RemoteKanbanGateway is permitted to invoke (V2-07, V2-44).
// Unrelated Core actions (e.g. config.set, harness.policy.set, secret.set) are
// rejected unconditionally with ErrViewActionForbidden.
var allowedKanbanCoreActions = map[model.ActionName]bool{
	model.ActionStatusGet:       true,
	model.ActionWorkspaceList:   true,
	model.ActionBranchList:      true,
	model.ActionTaskList:        true,
	model.ActionTaskGet:         true,
	model.ActionTaskAttempts:    true,
	model.ActionTaskCreate:      true,
	model.ActionTaskUpdate:      true,
	model.ActionTaskReport:      true,
	model.ActionTaskComplete:    true,
	model.ActionTaskCancel:      true,
	model.ActionTaskRetry:       true,
	model.ActionTaskTakeover:    true,
	model.ActionTaskVerify:      true,
	model.ActionSegmentList:     true,
	model.ActionSegmentRead:     true,
	model.ActionSegmentSteer:    true,
	model.ActionSegmentPause:    true,
	model.ActionSegmentResume:   true,
	model.ActionSegmentTakeover: true,
	model.ActionSegmentRelease:  true,
	model.ActionSegmentMessage:  true,
	model.ActionAgreementAdd:    true,
}

// IsKanbanAllowedCoreAction reports whether action is within Kanban's explicit
// managed Core action allowlist.
func IsKanbanAllowedCoreAction(action model.ActionName) bool {
	return allowedKanbanCoreActions[action]
}

// isKanbanAppViewScopedAction reports whether action is permitted under a
// server-issued CallerAppView scoped view grant for SystemAppBoardID.
func isKanbanAppViewScopedAction(action model.ActionName) bool {
	spec, ok := LookupSystemAppSpec(SystemAppBoardID)
	if !ok {
		return false
	}
	return slices.Contains(spec.AllowedCoreActions, action)
}

// translateKanbanActionError converts structured Core action errors (such as
// embedded *core.ActionExecError or *RemoteBridgeError) into *KanbanActionError
// without importing internal/core (preserving D32).
func translateKanbanActionError(err error) error {
	if err == nil {
		return nil
	}
	var kErr *KanbanActionError
	if errors.As(err, &kErr) {
		return err
	}
	var rErr *RemoteBridgeError
	if errors.As(err, &rErr) {
		return &KanbanActionError{
			Status:  rErr.StatusCode,
			Code:    rErr.Code,
			Message: rErr.Message,
			Details: rErr.Details,
		}
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		rv := reflect.ValueOf(cur)
		if rv.Kind() == reflect.Ptr && !rv.IsNil() {
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			continue
		}
		fStatus := rv.FieldByName("Status")
		fCode := rv.FieldByName("Code")
		fMsg := rv.FieldByName("Message")
		if fStatus.IsValid() && fStatus.Kind() == reflect.Int && fCode.IsValid() && fCode.Kind() == reflect.String && fMsg.IsValid() && fMsg.Kind() == reflect.String {
			var details any
			if fDet := rv.FieldByName("Details"); fDet.IsValid() && fDet.CanInterface() {
				details = fDet.Interface()
			}
			return &KanbanActionError{
				Status:  int(fStatus.Int()),
				Code:    fCode.String(),
				Message: fMsg.String(),
				Details: details,
			}
		}
	}
	return err
}

// InvokeAction submits req to Core's /v1/actions/invoke endpoint with stable
// client/request/version headers and translates RemoteBridgeError into KanbanActionError.
func (g *RemoteKanbanGateway) InvokeAction(ctx context.Context, _ model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	return g.invokeWithToken(ctx, g.scopedToken, req)
}

func (g *RemoteKanbanGateway) invokeWithToken(ctx context.Context, tokenOverride string, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	if g == nil || g.bridge == nil {
		return model.ActionInvokeResponse{}, ErrKanbanGatewayUnavailable
	}
	if !IsKanbanAllowedCoreAction(req.Action) {
		return model.ActionInvokeResponse{}, fmt.Errorf("%w: %s", ErrViewActionForbidden, req.Action)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.ClientID == "" {
		req.ClientID = g.bridge.ClientID()
	}
	if req.RequestID == "" {
		seq := g.reqSeq.Add(1)
		req.RequestID = fmt.Sprintf("%s-kanban-%d", req.ClientID, seq)
	}
	headers := map[string]string{
		"X-Doro-Client-ID":  req.ClientID,
		"X-Doro-Request-ID": req.RequestID,
	}
	if req.Workspace != "" {
		headers["X-Doro-Workspace"] = req.Workspace
	}
	if req.ExpectedVersion != nil {
		headers["X-Doro-Expected-Version"] = strconv.FormatInt(*req.ExpectedVersion, 10)
	}
	var (
		raw []byte
		err error
	)
	if tokenOverride != "" {
		g.bridge.mu.RLock()
		addr := g.bridge.addr
		g.bridge.mu.RUnlock()
		raw, err = g.bridge.doJSONWithEndpoint(ctx, addr, tokenOverride, http.MethodPost, "/v1/actions/invoke", req, headers)
	} else {
		raw, err = g.bridge.doJSON(ctx, http.MethodPost, "/v1/actions/invoke", req, headers)
	}
	if err != nil {
		return model.ActionInvokeResponse{}, translateKanbanActionError(err)
	}
	var out model.ActionInvokeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return model.ActionInvokeResponse{}, fmt.Errorf("kanban: decode action response: %w", err)
	}
	return out, nil
}

type adaptedKanbanGateway struct {
	inner KanbanCoreGateway
}

func (g *adaptedKanbanGateway) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	if g == nil || g.inner == nil {
		return model.ActionInvokeResponse{}, ErrKanbanGatewayUnavailable
	}
	if !IsKanbanAllowedCoreAction(req.Action) {
		return model.ActionInvokeResponse{}, fmt.Errorf("%w: %s", ErrViewActionForbidden, req.Action)
	}
	resp, err := g.inner.InvokeAction(ctx, caller, req)
	if err != nil {
		return model.ActionInvokeResponse{}, translateKanbanActionError(err)
	}
	return resp, nil
}

// KanbanReceiptAudit records a stale or out-of-order receipt rejected at the
// Kanban projection boundary without mutating newer card state (V2-13, V2-20).
type KanbanReceiptAudit struct {
	TaskID         string    `json:"task_id"`
	IncomingStatus string    `json:"incoming_status,omitempty"`
	IncomingVer    int       `json:"incoming_version,omitempty"`
	CurrentVer     int       `json:"current_version,omitempty"`
	Reason         string    `json:"reason"`
	ReceivedAt     time.Time `json:"received_at"`
}

// KanbanCard is the read-only UI projection of ONE authoritative Core ManagedTask.
// Identity is permanently keyed by TaskID — never by segment ID or title — so
// cross-harness takeovers, retries, segment seals, and reopens keep one card (tasks.md §2).
type KanbanCard struct {
	TaskID             string                     `json:"task_id"`
	Kind               model.TaskKind             `json:"kind"`
	Title              string                     `json:"title"`
	ReadableSource     string                     `json:"readable_source,omitempty"`
	Workspace          string                     `json:"workspace,omitempty"`
	AnchorMasterMsgID  string                     `json:"anchor_master_msg_id,omitempty"`
	AcceptanceCriteria []string                   `json:"acceptance_criteria,omitempty"`
	OriginSegmentID    string                     `json:"origin_segment_id,omitempty"`
	ActiveSegmentID    string                     `json:"active_segment_id,omitempty"`
	BranchRef          string                     `json:"branch_ref,omitempty"`
	WorktreePath       string                     `json:"worktree_path,omitempty"`
	WriteLeaseHeld     bool                       `json:"write_lease_held,omitempty"`
	Background         bool                       `json:"background,omitempty"`
	SegmentStatus      model.SegmentStatus        `json:"segment_status,omitempty"`
	PendingSteers      int                        `json:"pending_steers,omitempty"`
	Controller         string                     `json:"controller,omitempty"`
	TakenOver          bool                       `json:"taken_over,omitempty"`
	ControlVersion     int64                      `json:"control_version,omitempty"`
	Harness            model.HarnessKind          `json:"harness,omitempty"`
	Model              string                     `json:"model,omitempty"`
	ActiveAttemptID    string                     `json:"active_attempt_id,omitempty"`
	ActiveEpoch        uint64                     `json:"active_epoch,omitempty"`
	AttemptCount       int                        `json:"attempt_count,omitempty"`
	CumulativeRetries  int                        `json:"cumulative_retries,omitempty"`
	Attempts           []model.TaskAttempt        `json:"attempts,omitempty"`
	FailedCombos       []model.FailedComboRecord  `json:"failed_combos,omitempty"`
	ExternalRef        *model.ExternalTaskRef     `json:"external_ref,omitempty"`
	ExternalDisplayRef string                     `json:"external_display_ref,omitempty"`
	Status             string                     `json:"status"`
	DisplayPhase       KanbanDisplayPhase         `json:"display_phase"`
	StatusLabelZH      string                     `json:"status_label_zh"`
	Cancelling         bool                       `json:"cancelling,omitempty"`
	ConfirmPending     bool                       `json:"confirm_pending,omitempty"`
	SteeringInterrupt  bool                       `json:"steering_interrupt,omitempty"`
	NeedsVerification  bool                       `json:"needs_verification,omitempty"`
	VerificationReason string                     `json:"verification_reason,omitempty"`
	WaitingReason      string                     `json:"waiting_reason,omitempty"`
	FailureReason      string                     `json:"failure_reason,omitempty"`
	ProgressNote       string                     `json:"progress_note,omitempty"`
	Evidence           string                     `json:"evidence,omitempty"`
	HandoffRef         string                     `json:"handoff_ref,omitempty"`
	ReusedArtifacts    []string                   `json:"reused_artifacts,omitempty"`
	PendingOps         []model.PendingExternalOp  `json:"pending_ops,omitempty"`
	StaleReceipts      []model.StaleReceiptRecord `json:"stale_receipts,omitempty"`
	LocalStaleReceipts []KanbanReceiptAudit       `json:"local_stale_receipts,omitempty"`
	AvailableActions   []string                   `json:"available_actions,omitempty"`
	SegmentActions     []string                   `json:"segment_actions,omitempty"`
	Version            int                        `json:"version"`
	UpdatedBy          string                     `json:"updated_by,omitempty"`
	CreatedAt          time.Time                  `json:"created_at,omitempty"`
	UpdatedAt          time.Time                  `json:"updated_at,omitempty"`
}

func cloneKanbanCard(c KanbanCard) KanbanCard {
	out := c
	out.AcceptanceCriteria = slices.Clone(c.AcceptanceCriteria)
	out.Attempts = slices.Clone(c.Attempts)
	out.FailedCombos = slices.Clone(c.FailedCombos)
	out.ReusedArtifacts = slices.Clone(c.ReusedArtifacts)
	out.PendingOps = slices.Clone(c.PendingOps)
	out.StaleReceipts = slices.Clone(c.StaleReceipts)
	out.LocalStaleReceipts = slices.Clone(c.LocalStaleReceipts)
	out.AvailableActions = slices.Clone(c.AvailableActions)
	out.SegmentActions = slices.Clone(c.SegmentActions)
	if c.ExternalRef != nil {
		cp := *c.ExternalRef
		out.ExternalRef = &cp
	}
	return out
}

// KanbanTaskRef is a lightweight, request-scoped task reference frozen at the
// exact moment master submits a question or action about the selected Kanban card
// (tasks.md §2, V2-20, V2-23). It carries NO full segment transcript, NO unrelated
// documents, and NO credentials, and MUST be released once the query completes.
type KanbanTaskRef struct {
	RequestID        string             `json:"request_id"`
	ViewID           string             `json:"view_id"`
	AppID            string             `json:"app_id"`
	NavEpoch         uint64             `json:"nav_epoch"`
	Origin           string             `json:"origin"`
	TaskID           string             `json:"task_id"`
	DisplayRef       string             `json:"display_ref,omitempty"`
	Title            string             `json:"title"`
	Status           string             `json:"status"`
	DisplayPhase     KanbanDisplayPhase `json:"display_phase"`
	Workspace        string             `json:"workspace,omitempty"`
	ActiveSegmentID  string             `json:"active_segment_id,omitempty"`
	BranchRef        string             `json:"branch_ref,omitempty"`
	ExpectedVersion  int                `json:"expected_version"`
	ControlVersion   int64              `json:"control_version,omitempty"`
	AvailableActions []string           `json:"available_actions,omitempty"`
	FrozenAt         time.Time          `json:"frozen_at"`
	Ephemeral        bool               `json:"ephemeral"`
	Released         bool               `json:"released,omitempty"`
	Invalidated      bool               `json:"invalidated,omitempty"`
	InvalidatedNote  string             `json:"invalidated_note,omitempty"`
}

// AllowInMemoryOrDream reports false: transient selection refs never enter long-term memory.
func (r *KanbanTaskRef) AllowInMemoryOrDream() bool { return false }

// AllowInBackgroundDelegation reports false: transient selection refs never leak to background tasks.
func (r *KanbanTaskRef) AllowInBackgroundDelegation() bool { return false }

// LightweightSummary formats the minimal, reference-only prompt anchor for V2-23
// without dumping full segment transcripts, document bodies, or unrelated state.
func (r *KanbanTaskRef) LightweightSummary() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[看板任务引用 task_id=%s v%d status=%s", r.TaskID, r.ExpectedVersion, r.Status)
	if r.DisplayRef != "" {
		fmt.Fprintf(&b, " ref=%s", r.DisplayRef)
	}
	if r.ActiveSegmentID != "" {
		fmt.Fprintf(&b, " segment=%s", r.ActiveSegmentID)
	}
	b.WriteByte(']')
	if strings.TrimSpace(r.Title) != "" {
		b.WriteString(" ")
		b.WriteString(strings.TrimSpace(r.Title))
	}
	return b.String()
}

func (r *KanbanTaskRef) clone() *KanbanTaskRef {
	if r == nil {
		return nil
	}
	cp := *r
	cp.AvailableActions = slices.Clone(r.AvailableActions)
	return &cp
}

// KanbanQueryContext is the minimal observation payload produced when asking
// Dorothy about the currently selected Kanban task (V2-23).
type KanbanQueryContext struct {
	RequestID             string         `json:"request_id"`
	ObservationMode       string         `json:"observation_mode"` // always "reference_only"
	Ref                   *KanbanTaskRef `json:"ref"`
	Summary               string         `json:"summary"`
	FetchedFullBody       bool           `json:"fetched_full_body"`       // invariant: false
	AppContextInvoked     bool           `json:"app_context_invoked"`     // invariant: false
	ScreenshotTaken       bool           `json:"screenshot_taken"`        // invariant: false
	UnrelatedPayloadBytes int            `json:"unrelated_payload_bytes"` // invariant: 0
}

// KanbanSegmentInspection is the on-demand read-only result of viewing a task's
// backing segment document without preempting its controller (sessions.md §4, V2-61).
type KanbanSegmentInspection struct {
	TaskID   string                 `json:"task_id"`
	Segment  model.SegmentNode      `json:"segment"`
	Branch   model.BranchRefState   `json:"branch"`
	Messages []model.HistoryMessage `json:"messages"`
	Handoff  *model.SegmentHandoff  `json:"handoff,omitempty"`
	ReadOnly bool                   `json:"read_only"`
}

// KanbanCancelOutcome reports the exact outcome of a managed cancel request
// initiated from either the Kanban WebView or chat (V2-13, V2-16, V2-20).
type KanbanCancelOutcome struct {
	TaskID                          string             `json:"task_id"`
	Source                          string             `json:"source"` // "kanban" | "chat"
	SharedAction                    model.ActionName   `json:"shared_action"`
	ExpectedVersion                 *int               `json:"expected_version,omitempty"`
	ObservedCancellingBeforeConfirm bool               `json:"observed_cancelling_before_confirm"`
	Confirmed                       bool               `json:"confirmed"`
	Conflict                        bool               `json:"conflict,omitempty"`
	ConflictCode                    string             `json:"conflict_code,omitempty"`
	ErrorMessage                    string             `json:"error_message,omitempty"`
	FinalStatus                     string             `json:"final_status,omitempty"`
	FinalPhase                      KanbanDisplayPhase `json:"final_phase,omitempty"`
	BypassedModelTurn               bool               `json:"bypassed_model_turn"`
	WokeModel                       bool               `json:"woke_model"`
	Card                            KanbanCard         `json:"card"`
}

// KanbanMetrics tracks event classification, wake counts, control-path bypasses,
// stale-receipt rejections, and lightweight reference hygiene (V2-13, 14, 16, 20, 23).
type KanbanMetrics struct {
	LocalEditCount        int `json:"local_edit_count"`
	DocSaveCount          int `json:"doc_save_count"`
	AgreementRevCount     int `json:"agreement_rev_count"`
	ImmediateControlCount int `json:"immediate_control_count"`
	RefreshCount          int `json:"refresh_count"`
	ActualModelWakeCount  int `json:"actual_model_wake_count"`
	ReferenceOnlyQueries  int `json:"reference_only_queries"`
	TempRefsReleased      int `json:"temp_refs_released"`
	StaleReceiptsRejected int `json:"stale_receipts_rejected"`
	AppContextCalls       int `json:"app_context_calls"`
	ScreenshotsTaken      int `json:"screenshots_taken"`
}

// KanbanAuditEntry logs significant Kanban host control operations for verification.
type KanbanAuditEntry struct {
	Timestamp time.Time        `json:"timestamp"`
	Class     KanbanEventClass `json:"class"`
	Action    string           `json:"action"`
	TaskID    string           `json:"task_id,omitempty"`
	Source    string           `json:"source,omitempty"`
	Allowed   bool             `json:"allowed"`
	Note      string           `json:"note,omitempty"`
}

// KanbanAppOptions configures a KanbanApp wired to SidebarManager and Core.
type KanbanAppOptions struct {
	AppID       string
	Title       string
	Sidebar     *SidebarManager
	State       *State
	Gateway     KanbanCoreGateway
	OwnerCaller model.CallerIdentity
	Workspace   string
	Now         func() time.Time
}

// KanbanApp connects Dorothy's built-in Kanban system WebView App to real P2-10
// task/attempt/segment facts and Core's unified managed action gateway (Issue #18, D78).
//
// Invariants:
//   - Core holds the single source of truth for tasks, attempts, and segments.
//   - KanbanApp never runs a second scheduler or task state machine.
//   - Cards are stably keyed by TaskID across attempts, takeovers, seals, and reopens.
//   - Closing/reopening revokes view bindings and invalidates old selections without losing tasks.
//   - Canceling from Kanban and chat shares Core's identical ActionTaskCancel validation path.
type KanbanApp struct {
	appID     string
	title     string
	origin    string
	sidebar   *SidebarManager
	state     *State
	gateway   KanbanCoreGateway
	owner     model.CallerIdentity
	workspace string
	nowFn     func() time.Time

	mu                     sync.RWMutex
	cards                  map[string]KanbanCard
	cardOrder              []string
	branches               map[string]model.BranchRefState
	segments               map[string]model.SegmentNode
	selectedTaskID         string
	activeViewID           string
	darkTheme              bool
	hasSyncedOnce          bool
	lastSyncedEpoch        uint64
	lastSyncAttemptEpoch   uint64
	lastSyncErr            string
	checkedMissingSegments map[string]bool
	skipBootstrapSync      bool
	steerEpoch             uint64
	frozenRefs             map[string]*KanbanTaskRef
	releasedRefs           map[string]bool
	pendingCancels         map[string]bool
	steeringInterrupt      map[string]bool
	metrics                KanbanMetrics
	auditLog               []KanbanAuditEntry
	deliverables           *KanbanDeliverablesController
}

// AttachDeliverables binds a P4-01 KanbanDeliverablesController to this KanbanApp
// so desktop WebView renders and dorothyKanban.Dispatch commands seamlessly
// reuse the same side WebView for real diffs, failed checks, and deliverables.
func (k *KanbanApp) AttachDeliverables(d *KanbanDeliverablesController) {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.deliverables = d
	k.mu.Unlock()
}

// Deliverables returns the P4-01 deliverables controller bound to this KanbanApp, if any.
func (k *KanbanApp) Deliverables() *KanbanDeliverablesController {
	if k == nil {
		return nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.deliverables
}

// BuiltinKanbanDescriptor returns the authoritative system SideAppDescriptor for
// the P2-16 Kanban system WebView App (AppTrustSystem, dorothy-app://system-board).
func BuiltinKanbanDescriptor(appID, title string) SideAppDescriptor {
	id := strings.TrimSpace(appID)
	if id == "" {
		id = KanbanAppID
	}
	t := strings.TrimSpace(title)
	if t == "" {
		t = "任务看板"
	}
	origin := "dorothy-app://" + id
	return SideAppDescriptor{
		AppID:    id,
		Title:    t,
		Subtitle: "系统 App · 实时任务进度、差异审阅与控制",
		Trust:    AppTrustSystem,
		Origin:   origin,
		AllowedActions: map[ViewAction]bool{
			ViewActionReadSnapshot: true,
			ViewActionRefresh:      true,
			ViewActionSelectObject: true,
			ViewActionAttachDraft:  true,
		},
		GrantedObjects: map[string]bool{},
	}
}

// NewKanbanApp registers the Kanban system WebView App in SidebarManager and
// binds it to Core's managed action gateway.
func NewKanbanApp(opts KanbanAppOptions) (*KanbanApp, error) {
	if opts.Sidebar == nil {
		if opts.State != nil {
			opts.Sidebar = opts.State.Sidebar()
		} else {
			return nil, errors.New("kanban: sidebar manager is required")
		}
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = KanbanAppID
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "任务看板"
	}
	owner := opts.OwnerCaller
	if owner.Kind == "" {
		owner = model.CallerIdentity{
			Kind: model.CallerOwnerClient,
			ID:   "desktop-kanban",
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	desc := BuiltinKanbanDescriptor(appID, title)
	registerKanbanCatalog(opts.Sidebar, desc)

	app := &KanbanApp{
		appID:                  appID,
		title:                  title,
		origin:                 desc.Origin,
		sidebar:                opts.Sidebar,
		state:                  opts.State,
		gateway:                opts.Gateway,
		owner:                  owner,
		workspace:              strings.TrimSpace(opts.Workspace),
		nowFn:                  nowFn,
		cards:                  make(map[string]KanbanCard),
		branches:               make(map[string]model.BranchRefState),
		segments:               make(map[string]model.SegmentNode),
		checkedMissingSegments: make(map[string]bool),
		frozenRefs:             make(map[string]*KanbanTaskRef),
		releasedRefs:           make(map[string]bool),
		pendingCancels:         make(map[string]bool),
		steeringInterrupt:      make(map[string]bool),
	}

	opts.Sidebar.AddLifecycleListener(func(event, viewID, changedAppID string, _ uint64) {
		app.handleSidebarLifecycle(event, viewID, changedAppID)
	})
	if opts.State != nil && appID == KanbanAppID {
		opts.State.setKanbanApp(app)
	} else if opts.State == nil && IsBuiltinSystemAppID(appID) {
		// Standalone KanbanApp without State: register systemHTMLRenderer so
		// SidebarManager renders live binding metadata instead of stale CustomHTML.
		opts.Sidebar.SetSystemHTMLRenderer(func(renderAppID string, proj ViewSnapshotProjection, boot *SystemViewBootstrap, dark bool) string {
			if renderAppID == app.appID {
				return app.renderFromBootstrap(boot, dark)
			}
			return RenderSystemAppHTML(renderAppID, SystemAppProjection{Base: proj, ViewBootstrap: boot}, dark)
		})
	}

	return app, nil
}

// SetGateway sets or replaces the Core action gateway used by KanbanApp.
func (k *KanbanApp) SetGateway(gw KanbanCoreGateway) {
	k.mu.Lock()
	k.gateway = gw
	k.mu.Unlock()
}

func (k *KanbanApp) getGateway() KanbanCoreGateway {
	k.mu.RLock()
	gw := k.gateway
	k.mu.RUnlock()
	return gw
}

// invokeCoreAction enforces the strict Kanban action allowlist, routes
// CallerAppView-permitted actions through a live server-issued scoped view grant
// when available (D86, V2-44), and translates Core action errors consistently.
func (k *KanbanApp) invokeCoreAction(ctx context.Context, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.ActionInvokeResponse{}, ErrKanbanGatewayUnavailable
	}
	if !IsKanbanAllowedCoreAction(req.Action) {
		return model.ActionInvokeResponse{}, fmt.Errorf("%w: %s", ErrViewActionForbidden, req.Action)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	caller := k.owner
	scopedTok := ""
	if isKanbanAppViewScopedAction(req.Action) && k.state != nil && k.sidebar != nil {
		if binding, ok := k.sidebar.BindingFor(k.appID); ok {
			if binding.Revoked {
				return model.ActionInvokeResponse{}, ErrViewChannelRevoked
			}
			if spec, okSpec := LookupSystemAppSpec(k.appID); okSpec {
				if sysApps := k.state.SystemApps(); sysApps != nil {
					ident, tok, gErr := sysApps.ensureViewGrantWithToken(spec, binding)
					if gErr != nil {
						// Fail closed on any grant issuance failure or channel revocation;
						// only fall back to k.owner when the bridge itself has no view-grant support.
						if !errors.Is(gErr, ErrSystemActionUnavailable) {
							return model.ActionInvokeResponse{}, gErr
						}
					} else if ident.Kind == model.CallerAppView {
						caller = ident
						scopedTok = tok
					}
				}
			}
		}
	}

	var (
		resp model.ActionInvokeResponse
		err  error
	)
	if rkg, ok := gw.(*RemoteKanbanGateway); ok && scopedTok != "" {
		resp, err = rkg.invokeWithToken(ctx, scopedTok, req)
	} else {
		resp, err = gw.InvokeAction(ctx, caller, req)
	}
	if err != nil {
		return model.ActionInvokeResponse{}, translateKanbanActionError(err)
	}
	return resp, nil
}

// LastSyncError returns the most recent Core sync error observed during
// renderFromBootstrap / SyncFromCore (empty once a subsequent sync succeeds).
func (k *KanbanApp) LastSyncError() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.lastSyncErr
}

// extractExternalRefresher unwraps adaptedKanbanGateway and dynamically adapts
// embedded Core hosts exposing RefreshExternalTask(ctx, caller, taskID) (model.ManagedTask, *ActionExecError)
// without importing internal/core (preserving D32).
func extractExternalRefresher(gw KanbanCoreGateway) (KanbanExternalRefresher, bool) {
	if gw == nil {
		return nil, false
	}
	if r, ok := gw.(KanbanExternalRefresher); ok {
		return r, true
	}
	target := any(gw)
	if ag, ok := gw.(*adaptedKanbanGateway); ok && ag.inner != nil {
		if r, okInner := ag.inner.(KanbanExternalRefresher); okInner {
			return r, true
		}
		target = ag.inner
	}
	if adapted, ok := adaptReflectExternalRefresher(target); ok {
		return adapted, true
	}
	return nil, false
}

type reflectExternalRefresher struct {
	method reflect.Value
}

func (r reflectExternalRefresher) RefreshExternalTask(ctx context.Context, caller model.CallerIdentity, taskID string) (model.ManagedTask, error) {
	out := r.method.Call([]reflect.Value{
		reflect.ValueOf(ctx),
		reflect.ValueOf(caller),
		reflect.ValueOf(taskID),
	})
	var task model.ManagedTask
	if len(out) >= 1 && out[0].IsValid() {
		if t, ok := out[0].Interface().(model.ManagedTask); ok {
			task = t
		}
	}
	if len(out) >= 2 && out[1].IsValid() && !out[1].IsNil() {
		if err, ok := out[1].Interface().(error); ok {
			return task, translateKanbanActionError(err)
		}
	}
	return task, nil
}

var (
	reflectCtxType    = reflect.TypeOf((*context.Context)(nil)).Elem()
	reflectCallerType = reflect.TypeOf(model.CallerIdentity{})
	reflectStringType = reflect.TypeOf("")
	reflectTaskType   = reflect.TypeOf(model.ManagedTask{})
	reflectErrorType  = reflect.TypeOf((*error)(nil)).Elem()
)

func adaptReflectExternalRefresher(target any) (KanbanExternalRefresher, bool) {
	if target == nil {
		return nil, false
	}
	m := reflect.ValueOf(target).MethodByName("RefreshExternalTask")
	if !m.IsValid() {
		return nil, false
	}
	mt := m.Type()
	if mt.NumIn() != 3 || mt.NumOut() != 2 {
		return nil, false
	}
	if !mt.In(0).Implements(reflectCtxType) && mt.In(0) != reflectCtxType {
		return nil, false
	}
	if mt.In(1) != reflectCallerType || mt.In(2) != reflectStringType {
		return nil, false
	}
	if mt.Out(0) != reflectTaskType || !mt.Out(1).Implements(reflectErrorType) {
		return nil, false
	}
	return reflectExternalRefresher{method: m}, true
}

// detectKanbanGateway derives a KanbanCoreGateway from a desktop CoreBridge
// without importing internal/core (preserving D32 UI/Core package separation).
func detectKanbanGateway(bridge CoreBridge) KanbanCoreGateway {
	if bridge == nil {
		return nil
	}
	if rb, ok := bridge.(*RemoteBridge); ok {
		return NewRemoteKanbanGateway(rb)
	}
	if gw, ok := bridge.(KanbanCoreGateway); ok {
		return &adaptedKanbanGateway{inner: gw}
	}
	return nil
}

func (k *KanbanApp) renderFromBootstrap(boot *SystemViewBootstrap, dark bool) string {
	viewID := ""
	var navEpoch uint64
	origin := k.origin
	draft := ""
	if boot != nil {
		viewID = boot.ViewID
		navEpoch = boot.NavEpoch
		if boot.Origin != "" {
			origin = boot.Origin
		}
		draft = boot.LocalDraft
	}
	// When opened or refreshed directly from the desktop sidebar drawer (bypassing
	// KanbanApp.Open/Refresh), sync real Core tasks, branches, and segments once per
	// epoch so non-head background segments never degrade to controller=dot v1.
	// Segments already checked and confirmed absent (or epochs where sync already failed)
	// are NOT re-queried on every render so rendering never loops 2s blocking calls.
	if k.getGateway() != nil {
		k.mu.Lock()
		skip := k.skipBootstrapSync
		k.skipBootstrapSync = false
		epochChanged := navEpoch > 0 && navEpoch != k.lastSyncedEpoch && navEpoch != k.lastSyncAttemptEpoch
		if epochChanged {
			clear(k.checkedMissingSegments)
		}
		needSync := !skip && (!k.hasSyncedOnce || epochChanged || k.hasUnresolvedActiveSegmentLocked())
		if navEpoch > 0 && navEpoch == k.lastSyncAttemptEpoch && k.lastSyncErr != "" {
			needSync = false
		}
		k.mu.Unlock()
		if needSync {
			syncCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, syncErr := k.syncFactsFromCore(syncCtx, false)
			cancel()
			k.mu.Lock()
			if navEpoch > 0 {
				k.lastSyncAttemptEpoch = navEpoch
			}
			if syncErr != nil {
				k.lastSyncErr = syncErr.Error()
				k.hasSyncedOnce = true // prevent repeated 2s blocking sync loop on transient error until refresh
				k.recordAuditLocked(KanbanEventStateSync, "bootstrap_sync_failed", "", "kanban", false, syncErr.Error())
			} else {
				k.lastSyncErr = ""
				if navEpoch > 0 {
					k.lastSyncedEpoch = navEpoch
				}
			}
			k.mu.Unlock()
		}
	}
	if d := k.Deliverables(); d != nil && d.IsDeliverablesSubViewActive() {
		if htmlDoc := d.renderFromBootstrap(boot, dark); htmlDoc != "" {
			return htmlDoc
		}
	}
	return RenderKanbanDocument(k.Cards(), k.SelectedTaskID(), draft, viewID, navEpoch, origin, dark)
}

func (k *KanbanApp) hasUnresolvedActiveSegmentLocked() bool {
	for _, card := range k.cards {
		segID := strings.TrimSpace(card.ActiveSegmentID)
		if card.Kind != model.TaskKindExternalWorkflow && segID != "" {
			if _, ok := k.segments[segID]; !ok && !k.checkedMissingSegments[segID] {
				return true
			}
		}
	}
	return false
}

func (k *KanbanApp) effectiveDark() bool {
	if k.state != nil {
		k.state.mu.Lock()
		theme := strings.TrimSpace(k.state.config.Theme)
		k.state.mu.Unlock()
		if theme != "" {
			return strings.EqualFold(theme, "dark")
		}
	}
	k.mu.RLock()
	dark := k.darkTheme
	k.mu.RUnlock()
	return dark
}

// registerKanbanCatalog safely registers the Kanban system descriptor in SidebarManager
// without colliding with existing built-in system or sample catalog entries.
func registerKanbanCatalog(sb *SidebarManager, desc SideAppDescriptor) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if _, exists := sb.catalog[desc.AppID]; !exists {
		sb.catalogOrder = append(sb.catalogOrder, desc.AppID)
	}
	sb.catalog[desc.AppID] = desc.clone()
}

func (k *KanbanApp) AppID() string { return k.appID }

func (k *KanbanApp) now() time.Time {
	if k.nowFn != nil {
		return k.nowFn()
	}
	return time.Now()
}

func (k *KanbanApp) handleSidebarLifecycle(event, viewID, appID string) {
	if appID != k.appID {
		return
	}
	switch event {
	case "close", "closed", "crash", "render_process_gone", "origin_changed":
		k.mu.Lock()
		if k.activeViewID == "" || k.activeViewID == viewID {
			if event == "close" || event == "closed" {
				k.activeViewID = ""
			}
			k.selectedTaskID = ""
		}
		for _, ref := range k.frozenRefs {
			if ref.ViewID == viewID {
				ref.Invalidated = true
				ref.InvalidatedNote = "kanban_" + event
			}
		}
		k.mu.Unlock()
	case "refresh", "navigate":
		k.mu.Lock()
		if k.activeViewID == viewID {
			k.selectedTaskID = ""
		}
		k.hasSyncedOnce = false
		k.lastSyncAttemptEpoch = 0
		k.lastSyncErr = ""
		clear(k.checkedMissingSegments)
		for _, ref := range k.frozenRefs {
			if ref.ViewID == viewID {
				ref.Invalidated = true
				ref.InvalidatedNote = "kanban_" + event
			}
		}
		k.mu.Unlock()
	}
}

// Open opens the Kanban system WebView App in SidebarManager, synchronizes
// authoritative P2-10 task/attempt/segment facts from Core, renders offline HTML,
// and starts with an empty selection so old selections never carry across reopens (V2-13, V2-14).
func (k *KanbanApp) Open(ctx context.Context, dark bool) (*SideAppSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	k.mu.Lock()
	k.darkTheme = dark
	k.mu.Unlock()

	if gw := k.getGateway(); gw != nil {
		// If the current view binding is already revoked (e.g. crash recovery),
		// let SidebarManager.RefreshApp restore a fresh binding first so
		// renderFromBootstrap syncs under the newly issued scoped view grant.
		curBinding, hasBinding := k.sidebar.BindingFor(k.appID)
		if !hasBinding || !curBinding.Revoked {
			if _, err := k.syncFactsFromCore(ctx, false); err != nil {
				return nil, err
			}
			k.mu.Lock()
			k.skipBootstrapSync = true
			k.mu.Unlock()
		}
	}

	proj := k.buildProjection()
	k.updateCatalogPresentation(proj.Tasks, "")

	snap, err := k.sidebar.OpenApp(k.appID, proj, dark)
	if err != nil {
		k.mu.Lock()
		k.skipBootstrapSync = false
		k.mu.Unlock()
		return nil, err
	}

	k.mu.Lock()
	reusedPanel := k.activeViewID != "" && k.activeViewID == snap.ViewID
	k.activeViewID = snap.ViewID
	k.lastSyncedEpoch = snap.NavEpoch
	k.skipBootstrapSync = false
	if !reusedPanel {
		// V2-14: newly opened view never inherits stale selection.
		k.selectedTaskID = ""
	} else if snap.Selection != nil && strings.TrimSpace(snap.Selection.ObjectID) != "" {
		k.selectedTaskID = strings.TrimSpace(snap.Selection.ObjectID)
	}
	cards := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.Unlock()

	liveHTML := RenderKanbanDocument(cards, selID, k.panelDraft(), snap.ViewID, snap.NavEpoch, snap.Origin, dark)
	k.updateCatalogPresentation(proj.Tasks, liveHTML)
	k.syncLivePanelGrantsAndHTML(proj.Tasks, liveHTML, true)
	return snap, nil
}

// Close closes the Kanban WebView panel, revoking its channel binding and
// invalidating all view-scoped selections without losing or canceling any Core tasks (V2-13, V2-14).
func (k *KanbanApp) Close() bool {
	closed := k.sidebar.CloseApp(k.appID)
	k.mu.Lock()
	k.activeViewID = ""
	k.selectedTaskID = ""
	k.mu.Unlock()
	return closed
}

// Refresh re-fetches authoritative facts from Core, updates the mounted WebView DOM,
// rotates NavEpoch/ChannelToken, invalidates stale selection, and NEVER wakes the Agent (V2-14, V2-16).
func (k *KanbanApp) Refresh(ctx context.Context, dark bool) (*SideAppSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	k.mu.Lock()
	k.darkTheme = dark
	k.mu.Unlock()

	if gw := k.getGateway(); gw != nil {
		// If the current view binding is already revoked (e.g. crash recovery),
		// let SidebarManager.RefreshApp restore a fresh binding first so
		// renderFromBootstrap syncs under the newly issued scoped view grant.
		curBinding, hasBinding := k.sidebar.BindingFor(k.appID)
		if !hasBinding || !curBinding.Revoked {
			if _, err := k.syncFactsFromCore(ctx, false); err != nil {
				return nil, err
			}
			k.mu.Lock()
			k.skipBootstrapSync = true
			k.mu.Unlock()
		}
	}

	proj := k.buildProjection()
	k.updateCatalogPresentation(proj.Tasks, "")
	k.setLivePanelCustomHTML("", proj.Tasks)

	snap, err := k.sidebar.RefreshApp(k.appID, proj, dark)
	if err != nil {
		k.mu.Lock()
		k.skipBootstrapSync = false
		k.mu.Unlock()
		return nil, err
	}

	k.mu.Lock()
	k.activeViewID = snap.ViewID
	k.lastSyncedEpoch = snap.NavEpoch
	k.skipBootstrapSync = false
	k.selectedTaskID = ""
	k.metrics.RefreshCount++
	k.recordAuditLocked(KanbanEventStateSync, "refresh", "", "kanban", true, fmt.Sprintf("epoch=%d cards=%d", snap.NavEpoch, len(k.cards)))
	cards := k.cardsSliceLocked()
	k.mu.Unlock()

	liveHTML := RenderKanbanDocument(cards, "", k.panelDraft(), snap.ViewID, snap.NavEpoch, snap.Origin, dark)
	k.updateCatalogPresentation(proj.Tasks, liveHTML)
	k.syncLivePanelGrantsAndHTML(proj.Tasks, liveHTML, true)

	return snap, nil
}

func (k *KanbanApp) updateCatalogPresentation(tasks []ViewTaskProjection, htmlDoc string) {
	isSys := IsBuiltinSystemAppID(k.appID)
	k.sidebar.mu.Lock()
	defer k.sidebar.mu.Unlock()
	if desc, ok := k.sidebar.catalog[k.appID]; ok {
		// Never cache binding-specific HTML in catalog.CustomHTML for built-in system
		// apps so SidebarManager.OpenApp/RefreshApp always invokes SystemHTMLRenderer
		// with the live (ViewID, NavEpoch, Origin) bootstrap.
		if isSys {
			desc.CustomHTML = ""
		} else {
			desc.CustomHTML = htmlDoc
		}
		desc.GrantedObjects = syncBoardTaskGrants(desc.GrantedObjects, tasks)
		k.sidebar.catalog[k.appID] = desc
	}
}

func (k *KanbanApp) setLivePanelCustomHTML(htmlDoc string, tasks []ViewTaskProjection) {
	isSys := IsBuiltinSystemAppID(k.appID)
	k.sidebar.mu.Lock()
	defer k.sidebar.mu.Unlock()
	if panel, ok := k.sidebar.panels[k.appID]; ok {
		if isSys {
			panel.Descriptor.CustomHTML = ""
		} else {
			panel.Descriptor.CustomHTML = htmlDoc
		}
		panel.Descriptor.GrantedObjects = syncBoardTaskGrants(panel.Descriptor.GrantedObjects, tasks)
		if !panel.Binding.Revoked {
			panel.Binding.GrantedObjects = syncBoardTaskGrants(panel.Binding.GrantedObjects, tasks)
			bc := panel.Binding.Clone()
			k.sidebar.bindings[panel.Binding.ViewID] = &bc
		}
	}
}

func (k *KanbanApp) syncLivePanelGrantsAndHTML(tasks []ViewTaskProjection, htmlDoc string, reloadDOM bool) {
	isSys := IsBuiltinSystemAppID(k.appID)
	var inst WebViewInstance
	var origin string
	var boot *SystemViewBootstrap
	k.sidebar.mu.Lock()
	if panel, ok := k.sidebar.panels[k.appID]; ok {
		if isSys {
			panel.Descriptor.CustomHTML = ""
		} else {
			panel.Descriptor.CustomHTML = htmlDoc
		}
		panel.Descriptor.GrantedObjects = syncBoardTaskGrants(panel.Descriptor.GrantedObjects, tasks)
		if !panel.Binding.Revoked {
			panel.Binding.GrantedObjects = syncBoardTaskGrants(panel.Binding.GrantedObjects, tasks)
			bc := panel.Binding.Clone()
			k.sidebar.bindings[panel.Binding.ViewID] = &bc
		}
		if reloadDOM && panel.instance != nil && !panel.instance.IsDestroyed() {
			inst = panel.instance
			origin = panel.Binding.Origin
			// Sanitized non-secret bootstrap for in-place DOM patching (never includes ChannelToken).
			boot = &SystemViewBootstrap{
				AppID:      k.appID,
				ViewID:     panel.Binding.ViewID,
				NavEpoch:   panel.Binding.NavEpoch,
				Origin:     panel.Binding.Origin,
				LocalDraft: panel.LocalDraft,
				ScrollY:    panel.ScrollY,
			}
		}
	}
	k.sidebar.mu.Unlock()

	if inst != nil {
		applied := false
		if innerBody, okBody := extractSystemAppRootHTML(htmlDoc); okBody && boot != nil {
			bodyJSON, errB := json.Marshal(innerBody)
			bootJSON, errBoot := json.Marshal(boot)
			if errB == nil && errBoot == nil {
				script := fmt.Sprintf("(function(){ return typeof window.__dorothySystemApplyUpdate === 'function' ? Boolean(window.__dorothySystemApplyUpdate(%s, %s)) : false; })()", string(bodyJSON), string(bootJSON))
				if res, err := inst.Eval(script); err == nil {
					if okFlag, isBool := res.(bool); isBool && okFlag {
						applied = true
					}
				}
			}
		}
		if !applied {
			_ = inst.LoadHTML(htmlDoc, origin+"/")
		}
	}
}

func (k *KanbanApp) buildProjection() ViewSnapshotProjection {
	var proj ViewSnapshotProjection
	if k.state != nil {
		k.state.mu.Lock()
		proj = k.state.sanitizedViewProjectionLocked()
		k.state.mu.Unlock()
	} else {
		proj = ViewSnapshotProjection{
			Theme:     "light",
			FontSize:  14,
			UpdatedAt: k.now(),
		}
	}
	cards := k.Cards()
	proj.Tasks = make([]ViewTaskProjection, 0, len(cards))
	for _, c := range cards {
		proj.Tasks = append(proj.Tasks, ViewTaskProjection{
			ID:     c.TaskID,
			Title:  c.Title,
			Status: string(c.DisplayPhase),
		})
	}
	proj.UpdatedAt = k.now()
	return proj
}

// --- Authoritative Core Sync & Projection (D78, V2-13, V2-61) ---

// SyncFromCore queries Core's authoritative tasks, attempts, branches, and segments
// and projects them into stable single-card KanbanCards keyed by TaskID.
// Stale snapshots never overwrite newer already-confirmed versions.
func (k *KanbanApp) SyncFromCore(ctx context.Context) ([]KanbanCard, error) {
	return k.syncFactsFromCore(ctx, true)
}

func (k *KanbanApp) syncFactsFromCore(ctx context.Context, pushDOM bool) ([]KanbanCard, error) {
	if k.getGateway() == nil {
		return nil, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	k.mu.RLock()
	startSteerEpoch := k.steerEpoch
	k.mu.RUnlock()

	// 1. Fetch all managed tasks (paginated) from Core.
	var allTasks []model.ManagedTask
	page := 1
	for {
		paramsRaw, _ := json.Marshal(model.TaskListRequest{
			Workspace: k.workspace,
			Page:      page,
			PageSize:  200,
		})
		resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
			Action:    model.ActionTaskList,
			Workspace: k.workspace,
			Params:    paramsRaw,
		})
		if err != nil {
			return nil, err
		}
		listResp, err := decodeActionData[model.TaskListResponse](resp.Data)
		if err != nil {
			return nil, fmt.Errorf("kanban: decode task.list: %w", err)
		}
		allTasks = append(allTasks, listResp.Items...)
		if !listResp.HasMore || len(listResp.Items) == 0 {
			break
		}
		page++
	}

	// 2. Fetch live branches and segments (for controller, control_version, takeover, steer, lease info).
	branchesMap := make(map[string]model.BranchRefState)
	segmentsMap := make(map[string]model.SegmentNode)

	if brResp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:    model.ActionBranchList,
		Workspace: k.workspace,
	}); err == nil {
		if brList, dErr := decodeActionData[[]model.BranchRefState](brResp.Data); dErr == nil {
			for _, br := range brList {
				branchesMap[br.Ref] = br
			}
		}
	}

	segListSucceeded := false
	if segResp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:    model.ActionSegmentList,
		Workspace: k.workspace,
	}); err == nil {
		if segList, dErr := decodeActionData[model.SegmentListResponse](segResp.Data); dErr == nil {
			segListSucceeded = true
			for _, br := range segList.Branches {
				branchesMap[br.Ref] = br
			}
			for _, seg := range segList.Segments {
				segmentsMap[seg.SegmentID] = seg
			}
		}
	}

	// 3. Reconcile into stable TaskID-keyed projection respecting monotonic version fencing.
	// Full per-task attempt history (ActionTaskAttempts) is loaded lazily on-demand via
	// InspectTask so initial render / SyncFromCore stays O(1) RPCs (no N+1 per task).
	k.mu.Lock()
	steerRaced := k.steerEpoch != startSteerEpoch
	for _, br := range branchesMap {
		k.mergeBranchLocked(br)
	}
	for _, seg := range segmentsMap {
		k.mergeSegmentFromSyncLocked(seg, steerRaced)
		delete(k.checkedMissingSegments, seg.SegmentID)
	}

	seen := make(map[string]bool, len(allTasks))
	for _, t := range allTasks {
		if k.workspace != "" && strings.TrimSpace(t.Workspace) != k.workspace {
			continue
		}
		seen[t.ID] = true
		k.reconcileTaskLocked(t, nil)
		if segListSucceeded && t.Kind != model.TaskKindExternalWorkflow {
			if segID := strings.TrimSpace(t.SegmentID); segID != "" {
				if _, ok := k.segments[segID]; !ok {
					if k.checkedMissingSegments == nil {
						k.checkedMissingSegments = make(map[string]bool)
					}
					k.checkedMissingSegments[segID] = true
				}
			}
		}
	}
	if k.workspace != "" {
		for id, card := range k.cards {
			if strings.TrimSpace(card.Workspace) != k.workspace {
				delete(k.cards, id)
			}
		}
		filteredOrder := k.cardOrder[:0]
		for _, id := range k.cardOrder {
			if _, ok := k.cards[id]; ok {
				filteredOrder = append(filteredOrder, id)
			}
		}
		k.cardOrder = filteredOrder
	}
	// Preserve stable order sorted by CreatedAt then TaskID (no duplicate cards).
	k.rebuildOrderLocked()
	k.hasSyncedOnce = true
	k.lastSyncErr = ""
	out := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.Unlock()

	if pushDOM {
		dark := k.effectiveDark()
		// Update live WebView grants & DOM cleanly without waking the Agent.
		projTasks := make([]ViewTaskProjection, 0, len(out))
		for _, c := range out {
			projTasks = append(projTasks, ViewTaskProjection{
				ID:     c.TaskID,
				Title:  c.Title,
				Status: string(c.DisplayPhase),
			})
		}
		htmlDoc := k.renderHTMLWithLiveBinding(out, selID, k.panelDraft(), dark)
		k.updateCatalogPresentation(projTasks, htmlDoc)
		k.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
	}
	return out, nil
}

// SyncFromSnapshot reconciles Core's StateSnapshot (branches + tasks) into the
// Kanban projection using the same monotonic version fencing and workspace filter
// as SyncFromCore. Used by desktop State.Hydrate and EventSnapshot updates.
func (k *KanbanApp) SyncFromSnapshot(snap model.StateSnapshot) {
	k.mu.Lock()
	for _, br := range snap.Branches {
		if k.workspace != "" && strings.TrimSpace(br.WorkspaceID) != "" && strings.TrimSpace(br.WorkspaceID) != k.workspace {
			continue
		}
		k.mergeBranchLocked(br)
	}
	for _, t := range snap.Tasks {
		if k.workspace != "" && strings.TrimSpace(t.Workspace) != k.workspace {
			continue
		}
		k.reconcileTaskLocked(t, nil)
	}
	k.rebuildOrderLocked()
	cards := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.Unlock()
	dark := k.effectiveDark()

	projTasks := make([]ViewTaskProjection, 0, len(cards))
	for _, c := range cards {
		projTasks = append(projTasks, ViewTaskProjection{
			ID:     c.TaskID,
			Title:  c.Title,
			Status: string(c.DisplayPhase),
		})
	}
	htmlDoc := k.renderHTMLWithLiveBinding(cards, selID, k.panelDraft(), dark)
	k.updateCatalogPresentation(projTasks, htmlDoc)
	k.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
}

func (k *KanbanApp) mergeBranchLocked(br model.BranchRefState) bool {
	if strings.TrimSpace(br.Ref) == "" {
		return false
	}
	if existing, ok := k.branches[br.Ref]; ok {
		if existing.RefVersion > 0 && br.RefVersion > 0 && br.RefVersion < existing.RefVersion {
			return false
		}
		if existing.ControlVersion > 0 && br.ControlVersion > 0 && br.ControlVersion < existing.ControlVersion {
			return false
		}
	}
	k.branches[br.Ref] = br
	return true
}

func (k *KanbanApp) mergeSegmentLocked(seg model.SegmentNode) bool {
	return k.mergeSegmentFromSyncLocked(seg, false)
}

func (k *KanbanApp) mergeSegmentFromSyncLocked(seg model.SegmentNode, steerRaced bool) bool {
	if strings.TrimSpace(seg.SegmentID) == "" {
		return false
	}
	if existing, ok := k.segments[seg.SegmentID]; ok {
		if existing.ControlVersion > 0 && seg.ControlVersion > 0 && seg.ControlVersion < existing.ControlVersion {
			return false
		}
		if existing.IsTerminal() && !seg.IsTerminal() && seg.ControlVersion <= existing.ControlVersion {
			return false
		}
		// Prevent a concurrent SyncFromCore snapshot started BEFORE a newer steer event
		// (at equal ControlVersion) from downgrading PendingSteers > 0 back to 0.
		if steerRaced && seg.ControlVersion == existing.ControlVersion && existing.PendingSteers > 0 && seg.PendingSteers == 0 {
			seg.PendingSteers = existing.PendingSteers
		}
	}
	k.segments[seg.SegmentID] = seg
	return true
}

// reconcileTaskLocked merges one Core ManagedTask into the single TaskID card.
// Monotonic version & terminal finality fence out stale/out-of-order data (V2-13, V2-20).
func (k *KanbanApp) reconcileTaskLocked(task model.ManagedTask, detail *model.TaskAttemptsResponse) (bool, string) {
	if detail != nil && detail.Task.ID == task.ID && detail.Task.Version >= task.Version {
		task = detail.Task
	}
	if existing, ok := k.cards[task.ID]; ok {
		if task.Version > 0 && existing.Version > 0 && task.Version < existing.Version {
			reason := fmt.Sprintf("stale_task_version: incoming v%d < current v%d", task.Version, existing.Version)
			k.recordStaleReceiptLocked(task.ID, task.Status, task.Version, existing.Version, reason)
			return false, reason
		}
		if (existing.Status == "completed" || existing.Status == "cancelled") &&
			task.Status != existing.Status && task.Version <= existing.Version {
			reason := fmt.Sprintf("terminal_regression_blocked: %s cannot regress to %s", existing.Status, task.Status)
			k.recordStaleReceiptLocked(task.ID, task.Status, task.Version, existing.Version, reason)
			return false, reason
		}
	}

	card := k.projectCardLocked(task, detail)
	if prev, ok := k.cards[task.ID]; ok {
		card.LocalStaleReceipts = prev.LocalStaleReceipts
		if card.OriginSegmentID == "" {
			card.OriginSegmentID = prev.OriginSegmentID
		}
	}
	// Clear transient local pending cancel once Core reports a settled status.
	if task.Status == "completed" || task.Status == "cancelled" || task.Status == "needs_verification" {
		delete(k.pendingCancels, task.ID)
	}
	if task.Status == "completed" || task.Status == "cancelled" {
		delete(k.steeringInterrupt, task.ID)
	}
	k.cards[task.ID] = card
	if !slices.Contains(k.cardOrder, task.ID) {
		k.cardOrder = append(k.cardOrder, task.ID)
	}
	return true, ""
}

func (k *KanbanApp) projectCardLocked(task model.ManagedTask, detail *model.TaskAttemptsResponse) KanbanCard {
	var attempts []model.TaskAttempt
	pendingOps := slices.Clone(task.PendingOps)
	staleReceipts := slices.Clone(task.StaleReceipts)
	if detail != nil {
		attempts = slices.Clone(detail.Attempts)
		if len(detail.PendingOps) > 0 {
			pendingOps = slices.Clone(detail.PendingOps)
		}
		if len(detail.StaleReceipts) > 0 {
			staleReceipts = slices.Clone(detail.StaleReceipts)
		}
	} else if existing, ok := k.cards[task.ID]; ok && len(existing.Attempts) > 0 {
		attempts = slices.Clone(existing.Attempts)
	}

	originSeg := task.SegmentID
	if len(attempts) > 0 && strings.TrimSpace(attempts[0].SegmentID) != "" {
		originSeg = strings.TrimSpace(attempts[0].SegmentID)
	}

	var segNode model.SegmentNode
	hasSeg := false
	if task.SegmentID != "" {
		if s, ok := k.segments[task.SegmentID]; ok {
			segNode = s
			hasSeg = true
		}
	}
	var brState model.BranchRefState
	hasBr := false
	if task.BranchRef != "" {
		if br, ok := k.branches[task.BranchRef]; ok {
			brState = br
			hasBr = true
		}
	}

	controller := "dot"
	var controlVersion int64 = 1
	takenOver := false
	if hasSeg {
		if segNode.Controller != "" {
			controller = segNode.Controller
		}
		if segNode.ControlVersion > 0 {
			controlVersion = segNode.ControlVersion
		}
		takenOver = segNode.TakenOver
	}
	if hasBr && (brState.HeadSegmentID == task.SegmentID || task.SegmentID == "") {
		if brState.Controller != "" {
			controller = brState.Controller
		}
		if brState.ControlVersion > controlVersion {
			controlVersion = brState.ControlVersion
		}
		if brState.TakenOver {
			takenOver = true
		}
	}
	if task.Kind == model.TaskKindExternalWorkflow {
		if task.ExternalRef != nil {
			controller = "external:" + task.ExternalRef.Connection
		} else {
			controller = "external"
		}
	}

	var extCopy *model.ExternalTaskRef
	extDisplay := ""
	readableSource := "内部分叉任务"
	if task.Kind == model.TaskKindExternalWorkflow && task.ExternalRef != nil {
		cp := *task.ExternalRef
		extCopy = &cp
		extDisplay = cp.CanonicalDisplayRef()
		readableSource = "外部工作流 · " + extDisplay
	} else if task.BranchRef != "" {
		readableSource = "内部任务 · " + task.BranchRef
	}

	if hasSeg && segNode.PendingSteers == 0 {
		delete(k.steeringInterrupt, task.ID)
	}
	localCancelling := k.pendingCancels[task.ID]
	steeringInterrupt := k.steeringInterrupt[task.ID]

	phase := computeDisplayPhase(task, localCancelling, steeringInterrupt)
	confirmPending := phase == KanbanPhaseCancelling

	// Always recompute AvailableActions from current authoritative task.Status so
	// transitions (e.g. task.complete / task.update) never leak stale actions.
	avail := model.ComputeTaskAvailableActions(task)
	if task.Status == "failed" {
		// Legacy or externally persisted failed tasks expose failure-recovery actions,
		// never active-task report/complete controls.
		if task.Kind == model.TaskKindExternalWorkflow {
			avail = []string{"inspect", "refresh"}
		} else {
			avail = []string{"inspect", "retry", "takeover"}
		}
	}
	// External workflow tasks have no local attempt and must never expose local task.retry.
	if task.Kind == model.TaskKindExternalWorkflow {
		filtered := make([]string, 0, len(avail))
		for _, a := range avail {
			if a != "retry" {
				filtered = append(filtered, a)
			}
		}
		avail = filtered
	}
	// If awaiting cancel confirmation locally, never advertise premature cancelled or duplicate cancel.
	if confirmPending {
		avail = []string{"verify"}
	}

	segActions := computeSegmentActions(task, segNode, hasSeg, takenOver)

	var worktreePath string = task.WorktreePath
	if worktreePath == "" && hasSeg {
		worktreePath = segNode.WorkspaceDir
	}

	return KanbanCard{
		TaskID:             task.ID,
		Kind:               task.Kind,
		Title:              task.Title,
		ReadableSource:     readableSource,
		Workspace:          task.Workspace,
		AnchorMasterMsgID:  task.AnchorMasterMsgID,
		AcceptanceCriteria: slices.Clone(task.AcceptanceCriteria),
		OriginSegmentID:    originSeg,
		ActiveSegmentID:    task.SegmentID,
		BranchRef:          task.BranchRef,
		WorktreePath:       worktreePath,
		WriteLeaseHeld:     hasSeg && segNode.WriteLeaseHeld,
		Background:         hasSeg && segNode.Background,
		SegmentStatus:      segNode.Status,
		PendingSteers:      segNode.PendingSteers,
		Controller:         controller,
		TakenOver:          takenOver,
		ControlVersion:     controlVersion,
		Harness:            task.Harness,
		Model:              task.Model,
		ActiveAttemptID:    task.ActiveAttemptID,
		ActiveEpoch:        task.ActiveEpoch,
		AttemptCount:       task.AttemptCount,
		CumulativeRetries:  task.CumulativeRetries,
		Attempts:           attempts,
		FailedCombos:       slices.Clone(task.FailedCombos),
		ExternalRef:        extCopy,
		ExternalDisplayRef: extDisplay,
		Status:             task.Status,
		DisplayPhase:       phase,
		StatusLabelZH:      phase.LabelZH(),
		Cancelling:         task.Cancelling || localCancelling,
		ConfirmPending:     confirmPending,
		SteeringInterrupt:  steeringInterrupt && phase == KanbanPhaseSteeringInterrupt,
		NeedsVerification:  task.NeedsVerification,
		VerificationReason: task.VerificationReason,
		WaitingReason:      task.WaitingReason,
		FailureReason:      task.FailureReason,
		ProgressNote:       task.ProgressNote,
		Evidence:           task.Evidence,
		HandoffRef:         task.HandoffRef,
		ReusedArtifacts:    slices.Clone(task.ReusedArtifacts),
		PendingOps:         pendingOps,
		StaleReceipts:      staleReceipts,
		AvailableActions:   avail,
		SegmentActions:     segActions,
		Version:            task.Version,
		UpdatedBy:          task.UpdatedBy,
		CreatedAt:          task.CreatedAt,
		UpdatedAt:          task.UpdatedAt,
	}
}

func computeDisplayPhase(task model.ManagedTask, localCancelling, steeringInterrupt bool) KanbanDisplayPhase {
	switch task.Status {
	case "completed":
		return KanbanPhaseCompleted
	case "cancelled":
		return KanbanPhaseCancelled
	case "cancelling":
		return KanbanPhaseCancelling
	case "needs_verification":
		return KanbanPhaseNeedsVerification
	case "waiting_judge":
		return KanbanPhaseWaitingJudge
	case "blocked":
		return KanbanPhaseBlocked
	case "failed":
		return KanbanPhaseFailed
	}
	if localCancelling || task.Cancelling {
		return KanbanPhaseCancelling
	}
	if steeringInterrupt {
		return KanbanPhaseSteeringInterrupt
	}
	if task.Status == "pending" {
		return KanbanPhasePending
	}
	return KanbanPhaseInProgress
}

func computeSegmentActions(task model.ManagedTask, seg model.SegmentNode, hasSeg bool, takenOver bool) []string {
	if task.Kind == model.TaskKindExternalWorkflow || strings.TrimSpace(task.SegmentID) == "" {
		return nil
	}
	actions := []string{"view_segment"}
	if task.Status == "completed" || task.Status == "cancelled" || task.Status == "failed" || (hasSeg && seg.IsTerminal()) {
		return actions
	}
	if takenOver {
		actions = append(actions, "master_message", "release_segment")
	} else {
		actions = append(actions, "takeover_segment", "steer_soft", "steer_interrupt")
		if hasSeg && seg.Status == model.SegmentStatusPaused {
			actions = append(actions, "resume_segment")
		} else {
			actions = append(actions, "pause_segment")
		}
	}
	return actions
}

func (k *KanbanApp) rebuildOrderLocked() {
	sort.SliceStable(k.cardOrder, func(i, j int) bool {
		ci, oki := k.cards[k.cardOrder[i]]
		cj, okj := k.cards[k.cardOrder[j]]
		if !oki || !okj {
			return k.cardOrder[i] < k.cardOrder[j]
		}
		if !ci.CreatedAt.Equal(cj.CreatedAt) {
			return ci.CreatedAt.Before(cj.CreatedAt)
		}
		return ci.TaskID < cj.TaskID
	})
}

func (k *KanbanApp) recordStaleReceiptLocked(taskID, incomingStatus string, incomingVer, currentVer int, reason string) {
	k.metrics.StaleReceiptsRejected++
	audit := KanbanReceiptAudit{
		TaskID:         taskID,
		IncomingStatus: incomingStatus,
		IncomingVer:    incomingVer,
		CurrentVer:     currentVer,
		Reason:         reason,
		ReceivedAt:     k.now().UTC(),
	}
	if card, ok := k.cards[taskID]; ok {
		card.LocalStaleReceipts = append(card.LocalStaleReceipts, audit)
		k.cards[taskID] = card
	}
	k.recordAuditLocked(KanbanEventStateSync, "stale_receipt_rejected", taskID, "receipt", false, reason)
}

func (k *KanbanApp) recordAuditLocked(class KanbanEventClass, action, taskID, source string, allowed bool, note string) {
	entry := KanbanAuditEntry{
		Timestamp: k.now().UTC(),
		Class:     class,
		Action:    action,
		TaskID:    taskID,
		Source:    source,
		Allowed:   allowed,
		Note:      note,
	}
	if len(k.auditLog) >= maxKanbanAuditEntries {
		k.auditLog = append(k.auditLog[1:], entry)
	} else {
		k.auditLog = append(k.auditLog, entry)
	}
}

// ApplyEvent ingests a Core event stream update (EventTaskChanged, EventSegmentChanged,
// EventSegmentControlChanged, EventSegmentSteered, EventBranchHeadChanged).
// Stale versions or post-terminal regressions are rejected without mutating newer cards
// and NEVER overwrite a different selected card (V2-13, V2-20, V2-61).
func (k *KanbanApp) ApplyEvent(ev model.Event) (bool, string) {
	k.mu.Lock()
	applied := false
	rejectedReason := ""
	staleBefore := k.metrics.StaleReceiptsRejected
	var refreshSegmentID, refreshSegmentWS string

	switch ev.Kind {
	case model.EventTaskChanged:
		if ev.Task != nil {
			if k.workspace != "" && strings.TrimSpace(ev.Task.Workspace) != k.workspace {
				rejectedReason = "workspace_filtered"
				break
			}
			applied, rejectedReason = k.reconcileTaskLocked(*ev.Task, nil)
		}
	case model.EventSegmentChanged, model.EventSegmentControlChanged, model.EventSegmentSteered:
		if ev.Segment != nil {
			seg := *ev.Segment
			if k.workspace != "" && strings.TrimSpace(seg.WorkspaceID) != "" && strings.TrimSpace(seg.WorkspaceID) != k.workspace {
				rejectedReason = "workspace_filtered"
				break
			}
			if prevSeg, hasPrev := k.segments[seg.SegmentID]; hasPrev {
				if seg.ControlVersion > 0 && prevSeg.ControlVersion > 0 && seg.ControlVersion < prevSeg.ControlVersion {
					rejectedReason = fmt.Sprintf("stale_segment_control_version: incoming v%d < current v%d", seg.ControlVersion, prevSeg.ControlVersion)
					k.metrics.StaleReceiptsRejected++
					k.recordAuditLocked(KanbanEventStateSync, "stale_segment_event_rejected", seg.TaskID, "segment_event", false, rejectedReason)
					break
				}
				if prevSeg.IsTerminal() && !seg.IsTerminal() && seg.ControlVersion <= prevSeg.ControlVersion {
					rejectedReason = fmt.Sprintf("stale_terminal_segment_regression: %s cannot regress to %s", prevSeg.Status, seg.Status)
					k.metrics.StaleReceiptsRejected++
					k.recordAuditLocked(KanbanEventStateSync, "stale_segment_event_rejected", seg.TaskID, "segment_event", false, rejectedReason)
					break
				}
			}
			// Also fence against any branch head or card that already holds a higher ControlVersion.
			staleAgainstCard := false
			for _, card := range k.cards {
				if card.ActiveSegmentID == seg.SegmentID && seg.ControlVersion > 0 && card.ControlVersion > 0 && seg.ControlVersion < card.ControlVersion {
					rejectedReason = fmt.Sprintf("stale_segment_control_version: incoming v%d < card v%d", seg.ControlVersion, card.ControlVersion)
					k.recordStaleReceiptLocked(card.TaskID, string(seg.Status), int(seg.ControlVersion), int(card.ControlVersion), rejectedReason)
					staleAgainstCard = true
				}
			}
			if staleAgainstCard {
				break
			}

			k.segments[seg.SegmentID] = seg
			if br, ok := k.branches[seg.Ref]; ok && br.HeadSegmentID == seg.SegmentID {
				if seg.ControlVersion == 0 || seg.ControlVersion >= br.ControlVersion {
					br.Controller = seg.Controller
					br.TakenOver = seg.TakenOver
					if seg.ControlVersion > br.ControlVersion {
						br.ControlVersion = seg.ControlVersion
					}
					k.branches[seg.Ref] = br
				}
			}
			for id, card := range k.cards {
				if card.ActiveSegmentID == seg.SegmentID {
					card.SegmentStatus = seg.Status
					card.PendingSteers = seg.PendingSteers
					card.WriteLeaseHeld = seg.WriteLeaseHeld
					card.Background = seg.Background
					if seg.Controller != "" {
						card.Controller = seg.Controller
					}
					card.TakenOver = seg.TakenOver
					if seg.ControlVersion > card.ControlVersion {
						card.ControlVersion = seg.ControlVersion
					}
					if ev.Kind == model.EventSegmentSteered && ev.Steer != nil && ev.Steer.Mode == model.SteerModeInterrupt && !seg.IsTerminal() {
						k.steerEpoch++
						k.steeringInterrupt[id] = true
						if card.Status != "completed" && card.Status != "cancelled" && card.Status != "cancelling" {
							card.SteeringInterrupt = true
							card.DisplayPhase = KanbanPhaseSteeringInterrupt
							card.StatusLabelZH = card.DisplayPhase.LabelZH()
						}
					} else if ev.Kind == model.EventSegmentSteered && seg.PendingSteers > 0 {
						k.steerEpoch++
					}
					if seg.PendingSteers == 0 {
						k.steerEpoch++
						delete(k.steeringInterrupt, id)
						card.SteeringInterrupt = false
						card.DisplayPhase = computeDisplayPhase(model.ManagedTask{
							ID:         card.TaskID,
							Status:     card.Status,
							Cancelling: card.Cancelling,
						}, k.pendingCancels[id], false)
						card.StatusLabelZH = card.DisplayPhase.LabelZH()
						card.ConfirmPending = card.DisplayPhase == KanbanPhaseCancelling
					}
					card.SegmentActions = computeSegmentActions(model.ManagedTask{
						ID:        card.TaskID,
						Kind:      card.Kind,
						SegmentID: card.ActiveSegmentID,
						Status:    card.Status,
					}, seg, true, card.TakenOver)
					k.cards[id] = card
					applied = true
				}
			}
		}
	case model.EventMessageAdded:
		// Never guess PendingSteers decrement per reply (1 turn can consume multiple
		// steers, or a new steer can arrive mid-turn). Instead mark the segment for
		// authoritative Core segment.read reconciliation outside k.mu.
		if ev.Message != nil && strings.TrimSpace(ev.Message.SegmentID) != "" && ev.Message.Speaker == model.SpeakerDot {
			segID := strings.TrimSpace(ev.Message.SegmentID)
			for id, card := range k.cards {
				if card.ActiveSegmentID == segID && (k.steeringInterrupt[id] || card.SteeringInterrupt || card.PendingSteers > 0 || card.DisplayPhase == KanbanPhaseSteeringInterrupt) {
					refreshSegmentID = segID
					refreshSegmentWS = card.Workspace
					break
				}
			}
		}
	case model.EventBranchHeadChanged:
		if ev.BranchChange != nil {
			bc := *ev.BranchChange
			if k.workspace != "" && strings.TrimSpace(bc.WorkspaceID) != "" && strings.TrimSpace(bc.WorkspaceID) != k.workspace {
				rejectedReason = "workspace_filtered"
				break
			}
			if prevBr, ok := k.branches[bc.BranchRef]; ok && bc.RefVersion > 0 && prevBr.RefVersion > 0 && bc.RefVersion < prevBr.RefVersion {
				rejectedReason = fmt.Sprintf("stale_branch_ref_version: incoming v%d < current v%d", bc.RefVersion, prevBr.RefVersion)
				k.metrics.StaleReceiptsRejected++
				k.recordAuditLocked(KanbanEventStateSync, "stale_branch_event_rejected", bc.BranchRef, "branch_event", false, rejectedReason)
				break
			}
			br := k.branches[bc.BranchRef]
			br.Ref = bc.BranchRef
			br.HeadSegmentID = bc.NewSegmentID
			br.RefVersion = bc.RefVersion
			if bc.WorkspaceID != "" {
				br.WorkspaceID = bc.WorkspaceID
			}
			k.branches[bc.BranchRef] = br
			applied = true
		}
	}

	staleAdded := k.metrics.StaleReceiptsRejected > staleBefore
	cards := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.Unlock()

	if refreshSegmentID != "" && k.getGateway() != nil {
		if refreshed := k.reconcileSegmentSteerStateFromCore(refreshSegmentID, refreshSegmentWS); refreshed {
			applied = true
			k.mu.RLock()
			cards = k.cardsSliceLocked()
			selID = k.selectedTaskID
			k.mu.RUnlock()
		}
	}
	dark := k.effectiveDark()

	if applied || staleAdded {
		projTasks := make([]ViewTaskProjection, 0, len(cards))
		for _, c := range cards {
			projTasks = append(projTasks, ViewTaskProjection{
				ID:     c.TaskID,
				Title:  c.Title,
				Status: string(c.DisplayPhase),
			})
		}
		htmlDoc := k.renderHTMLWithLiveBinding(cards, selID, k.panelDraft(), dark)
		k.updateCatalogPresentation(projTasks, htmlDoc)
		k.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
	}
	return applied, rejectedReason
}

// reconcileSegmentSteerStateFromCore queries Core's authoritative ActionSegmentRead
// after a Dot reply so PendingSteers / steeringInterrupt always reflect Core's
// true queue state (handling multi-steer single-turn consumption and mid-turn steers).
func (k *KanbanApp) reconcileSegmentSteerStateFromCore(segID, workspace string) bool {
	if strings.TrimSpace(segID) == "" || k.getGateway() == nil {
		return false
	}
	k.mu.RLock()
	startEpoch := k.steerEpoch
	k.mu.RUnlock()

	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := k.invokeCoreAction(readCtx, model.ActionInvokeRequest{
		Action:    model.ActionSegmentRead,
		TargetID:  segID,
		Workspace: workspace,
	})
	if err != nil {
		return false
	}
	readResp, dErr := decodeActionData[model.SegmentViewResponse](resp.Data)
	if dErr != nil || readResp.Segment.SegmentID == "" {
		return false
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	steerRaced := k.steerEpoch != startEpoch
	segAccepted := k.mergeSegmentFromSyncLocked(readResp.Segment, steerRaced)
	if !segAccepted {
		return false
	}
	curSeg := k.segments[readResp.Segment.SegmentID]
	k.steerEpoch++
	changed := false
	for id, card := range k.cards {
		if card.ActiveSegmentID != curSeg.SegmentID {
			continue
		}
		card.PendingSteers = curSeg.PendingSteers
		card.SegmentStatus = curSeg.Status
		if curSeg.PendingSteers == 0 {
			delete(k.steeringInterrupt, id)
			card.SteeringInterrupt = false
			card.DisplayPhase = computeDisplayPhase(model.ManagedTask{
				ID:         card.TaskID,
				Status:     card.Status,
				Cancelling: card.Cancelling,
			}, k.pendingCancels[id], false)
			card.StatusLabelZH = card.DisplayPhase.LabelZH()
			card.ConfirmPending = card.DisplayPhase == KanbanPhaseCancelling
		}
		k.cards[id] = card
		changed = true
	}
	return changed
}

// ApplyLateCancelReceipt processes a delayed/out-of-order receipt for taskID.
// It strictly targets taskID (NEVER the currently selected card if different) and
// rejects stale versions or post-terminal regressions (V2-20).
func (k *KanbanApp) ApplyLateCancelReceipt(taskID string, receipt model.ManagedTask) (bool, string) {
	if strings.TrimSpace(taskID) == "" || receipt.ID != strings.TrimSpace(taskID) {
		k.mu.Lock()
		k.recordStaleReceiptLocked(taskID, receipt.Status, receipt.Version, 0, "receipt_task_id_mismatch")
		k.mu.Unlock()
		return false, "receipt_task_id_mismatch"
	}
	return k.ApplyEvent(model.Event{
		Kind:      model.EventTaskChanged,
		Timestamp: k.now().UTC(),
		Task:      &receipt,
	})
}

// --- Read-Only Card Inspection ---

// Cards returns an ordered deep-copied slice of all projected Kanban cards (one per TaskID).
func (k *KanbanApp) Cards() []KanbanCard {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.cardsSliceLocked()
}

func (k *KanbanApp) cardsSliceLocked() []KanbanCard {
	out := make([]KanbanCard, 0, len(k.cardOrder))
	for _, id := range k.cardOrder {
		if c, ok := k.cards[id]; ok {
			out = append(out, cloneKanbanCard(c))
		}
	}
	return out
}

// Card returns the projected KanbanCard for taskID, if present.
func (k *KanbanApp) Card(taskID string) (KanbanCard, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	c, ok := k.cards[strings.TrimSpace(taskID)]
	if !ok {
		return KanbanCard{}, false
	}
	return cloneKanbanCard(c), true
}

// Metrics returns a copy of KanbanApp's event-classification and wake counters.
func (k *KanbanApp) Metrics() KanbanMetrics {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.metrics
}

// AuditLog returns a copy of the Kanban audit trail.
func (k *KanbanApp) AuditLog() []KanbanAuditEntry {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]KanbanAuditEntry, len(k.auditLog))
	copy(out, k.auditLog)
	return out
}

// RenderHTML produces the self-contained offline Kanban HTML document with
// non-secret live view binding attributes (data-view-id, data-nav-epoch, data-origin).
func (k *KanbanApp) RenderHTML(dark bool) string {
	return k.renderHTMLWithLiveBinding(k.Cards(), k.SelectedTaskID(), k.panelDraft(), dark)
}

func (k *KanbanApp) renderHTMLWithLiveBinding(cards []KanbanCard, selectedTaskID, filterDraft string, dark bool) string {
	viewID := ""
	var navEpoch uint64
	origin := k.origin
	if k.sidebar != nil {
		if binding, ok := k.sidebar.BindingFor(k.appID); ok && !binding.Revoked {
			viewID = binding.ViewID
			navEpoch = binding.NavEpoch
			if binding.Origin != "" {
				origin = binding.Origin
			}
		}
	}
	return RenderKanbanDocument(cards, selectedTaskID, filterDraft, viewID, navEpoch, origin, dark)
}

func (k *KanbanApp) panelDraft() string {
	snap := k.sidebar.Snapshot()
	for _, tab := range snap.OpenTabs {
		if tab.AppID == k.appID {
			return tab.LocalDraft
		}
	}
	return ""
}

// --- Selection & Send-Time Freeze (V2-14, V2-20, V2-23) ---

// SelectCard selects a Kanban card strictly by TaskID (never by row index or title),
// binding the selection to the active view's (ViewID, NavEpoch, Origin) with zero model wake.
func (k *KanbanApp) SelectCard(taskID string) (*ViewSelectionRef, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, ErrKanbanTaskNotFound
	}
	binding, ok := k.sidebar.BindingFor(k.appID)
	if !ok || binding.Revoked {
		return nil, ErrViewChannelRevoked
	}

	k.mu.RLock()
	card, exists := k.cards[id]
	k.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrKanbanTaskNotFound, id)
	}

	rangeLbl := fmt.Sprintf("task:%s v%d", card.TaskID, card.Version)
	if card.ExternalDisplayRef != "" {
		rangeLbl = fmt.Sprintf("%s (task:%s v%d)", card.ExternalDisplayRef, card.TaskID, card.Version)
	}
	ref, err := k.sidebar.SetPanelSelection(k.appID, card.TaskID, card.Title, rangeLbl)
	if err != nil {
		return nil, err
	}

	k.mu.Lock()
	k.selectedTaskID = card.TaskID
	k.activeViewID = binding.ViewID
	k.recordAuditLocked(KanbanEventLocalUI, "select_card", card.TaskID, "kanban", true, rangeLbl)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return ref, nil
}

// ClearSelection clears the currently selected Kanban card.
func (k *KanbanApp) ClearSelection() {
	k.sidebar.ClearPanelSelection(k.appID)
	k.mu.Lock()
	k.selectedTaskID = ""
	k.mu.Unlock()
	k.pushRenderedDOM()
}

// SelectedTaskID returns the currently selected TaskID (empty if closed or unselected).
func (k *KanbanApp) SelectedTaskID() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.selectedTaskID
}

// FreezeSelectedTaskRef freezes the currently selected Kanban card's lightweight
// reference at the exact moment the user submits a chat message or control intent
// (tasks.md §2, V2-20, V2-23). Subsequent selection switches never drift this ref.
func (k *KanbanApp) FreezeSelectedTaskRef(requestID string) (*KanbanTaskRef, error) {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return nil, errors.New("kanban: request_id is required to freeze selection")
	}
	binding, ok := k.sidebar.BindingFor(k.appID)
	if !ok || binding.Revoked {
		return nil, ErrKanbanRefExpired
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	selID := strings.TrimSpace(k.selectedTaskID)
	if selID == "" {
		return nil, ErrKanbanNoSelection
	}
	card, exists := k.cards[selID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrKanbanTaskNotFound, selID)
	}

	ref := &KanbanTaskRef{
		RequestID:        reqID,
		ViewID:           binding.ViewID,
		AppID:            k.appID,
		NavEpoch:         binding.NavEpoch,
		Origin:           binding.Origin,
		TaskID:           card.TaskID,
		DisplayRef:       card.ExternalDisplayRef,
		Title:            card.Title,
		Status:           card.Status,
		DisplayPhase:     card.DisplayPhase,
		Workspace:        card.Workspace,
		ActiveSegmentID:  card.ActiveSegmentID,
		BranchRef:        card.BranchRef,
		ExpectedVersion:  card.Version,
		ControlVersion:   card.ControlVersion,
		AvailableActions: slices.Clone(card.AvailableActions),
		FrozenAt:         k.now().UTC(),
		Ephemeral:        true,
	}
	delete(k.releasedRefs, reqID)
	k.frozenRefs[reqID] = ref
	return ref.clone(), nil
}

// ResolveQueryRef returns the lightweight, reference-only query payload for a
// frozen Kanban task reference without fetching full transcripts, invoking optional
// App Context, capturing screenshots, or leaking unrelated documents (V2-23).
func (k *KanbanApp) ResolveQueryRef(requestID string) (KanbanQueryContext, error) {
	reqID := strings.TrimSpace(requestID)
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.releasedRefs[reqID] {
		return KanbanQueryContext{}, ErrKanbanRefReleased
	}
	ref, ok := k.frozenRefs[reqID]
	if !ok || ref == nil {
		return KanbanQueryContext{}, ErrKanbanRefNotFound
	}
	if ref.Released {
		return KanbanQueryContext{}, ErrKanbanRefReleased
	}
	if ref.Invalidated {
		return KanbanQueryContext{}, ErrKanbanRefExpired
	}

	// Refresh lightweight card status from current Core projection if still present,
	// without ever changing ref.TaskID or reading unrelated payloads.
	refCopy := ref.clone()
	if cur, exists := k.cards[refCopy.TaskID]; exists {
		refCopy.Status = cur.Status
		refCopy.DisplayPhase = cur.DisplayPhase
		refCopy.AvailableActions = slices.Clone(cur.AvailableActions)
	}

	k.metrics.ReferenceOnlyQueries++
	k.recordAuditLocked(KanbanEventLocalUI, "resolve_query_ref", refCopy.TaskID, "chat", true, "reference_only; full_body=false")

	return KanbanQueryContext{
		RequestID:             reqID,
		ObservationMode:       "reference_only",
		Ref:                   refCopy,
		Summary:               refCopy.LightweightSummary(),
		FetchedFullBody:       false,
		AppContextInvoked:     false,
		ScreenshotTaken:       false,
		UnrelatedPayloadBytes: 0,
	}, nil
}

// ReleaseQueryRef releases a temporary frozen Kanban task reference immediately
// once the query finishes so it cannot leak across turns or into memory (V2-23).
func (k *KanbanApp) ReleaseQueryRef(requestID string) bool {
	reqID := strings.TrimSpace(requestID)
	k.mu.Lock()
	defer k.mu.Unlock()
	ref, ok := k.frozenRefs[reqID]
	if !ok {
		return false
	}
	ref.Released = true
	delete(k.frozenRefs, reqID)
	k.releasedRefs[reqID] = true
	k.metrics.TempRefsReleased++
	k.recordAuditLocked(KanbanEventLocalUI, "release_query_ref", ref.TaskID, "chat", true, "released")
	return true
}

// --- Bidirectional Managed Cancel & External Verification (V2-13, V2-16, V2-20) ---

// CancelTaskFromKanban submits a task cancellation from the Kanban WebView card.
// It validates the live view binding, enters "cancelling" (never prematurely showing
// "cancelled"), executes immediately on Core's direct control path without waiting
// on any in-flight model turn, and reconciles the confirmed result strictly to taskID.
func (k *KanbanApp) CancelTaskFromKanban(ctx context.Context, taskID string, expectedVersion *int, reason string) (KanbanCancelOutcome, error) {
	if err := k.requireLiveViewChannel(taskID); err != nil {
		return KanbanCancelOutcome{}, err
	}
	return k.executeManagedCancel(ctx, "kanban", taskID, expectedVersion, reason)
}

// CancelTaskFromChat cancels the exact task captured in a send-time frozen
// KanbanTaskRef through the EXACT SAME Core ActionTaskCancel validation path as
// Kanban UI cancellations (V2-20). Switching the Kanban selection after freeze
// never redirects this cancellation, while closing/refreshing the view invalidates
// the frozen ref cleanly with ErrKanbanRefExpired (V2-14).
func (k *KanbanApp) CancelTaskFromChat(ctx context.Context, ref *KanbanTaskRef, reason string) (KanbanCancelOutcome, error) {
	if ref == nil || strings.TrimSpace(ref.TaskID) == "" || strings.TrimSpace(ref.RequestID) == "" {
		return KanbanCancelOutcome{}, ErrKanbanRefNotFound
	}
	reqID := strings.TrimSpace(ref.RequestID)
	k.mu.RLock()
	released := k.releasedRefs[reqID]
	stored, exists := k.frozenRefs[reqID]
	var storedCopy *KanbanTaskRef
	if exists && stored != nil {
		storedCopy = stored.clone()
	}
	k.mu.RUnlock()
	if released || ref.Released {
		return KanbanCancelOutcome{}, ErrKanbanRefReleased
	}
	if storedCopy == nil {
		return KanbanCancelOutcome{}, ErrKanbanRefNotFound
	}
	if storedCopy.Invalidated || ref.Invalidated {
		return KanbanCancelOutcome{}, ErrKanbanRefExpired
	}
	if storedCopy.TaskID != ref.TaskID || storedCopy.ExpectedVersion != ref.ExpectedVersion {
		return KanbanCancelOutcome{}, ErrKanbanRefExpired
	}
	ver := storedCopy.ExpectedVersion
	return k.executeManagedCancel(ctx, "chat", storedCopy.TaskID, &ver, reason)
}

// executeManagedCancel is the single shared cancellation path for BOTH Kanban UI
// and chat/conversation triggers (D81, D102, V2-13, V2-16, V2-20).
func (k *KanbanApp) executeManagedCancel(
	ctx context.Context,
	source string,
	taskID string,
	expectedVersion *int,
	reason string,
) (KanbanCancelOutcome, error) {
	gw := k.getGateway()
	if gw == nil {
		return KanbanCancelOutcome{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return KanbanCancelOutcome{}, ErrKanbanTaskNotFound
	}

	outcome := KanbanCancelOutcome{
		TaskID:            id,
		Source:            source,
		SharedAction:      model.ActionTaskCancel,
		BypassedModelTurn: true,
		WokeModel:         false,
	}

	var effVer *int
	var ws string
	var prevStatus string
	var prevPhase KanbanDisplayPhase
	var prevAvail []string
	var prevHadCard bool

	k.mu.Lock()
	if card, ok := k.cards[id]; ok {
		prevHadCard = true
		prevStatus = card.Status
		prevPhase = card.DisplayPhase
		prevAvail = slices.Clone(card.AvailableActions)
		ws = card.Workspace
		if expectedVersion != nil {
			v := *expectedVersion
			effVer = &v
		} else if card.Version > 0 {
			v := card.Version
			effVer = &v
		}
		// Immediately mark pending cancel ("正在请求取消") while awaiting Core confirmation;
		// NEVER prematurely mark "cancelled" (V2-20)!
		if card.Status != "completed" && card.Status != "cancelled" {
			k.pendingCancels[id] = true
			card.Cancelling = true
			card.ConfirmPending = true
			card.DisplayPhase = KanbanPhaseCancelling
			card.StatusLabelZH = KanbanPhaseCancelling.LabelZH()
			card.AvailableActions = []string{"verify"}
			k.cards[id] = card
			outcome.ObservedCancellingBeforeConfirm = true
		}
	} else if expectedVersion != nil {
		v := *expectedVersion
		effVer = &v
	}
	k.metrics.ImmediateControlCount++
	k.mu.Unlock()

	// Push the "正在请求取消" state to the live WebView DOM BEFORE blocking on Core/remote
	// confirmation so the user immediately sees cancelling (never prematurely cancelled).
	if outcome.ObservedCancellingBeforeConfirm {
		k.pushRenderedDOM()
	}

	outcome.ExpectedVersion = effVer

	cancelReq := model.TaskCancelRequest{
		Reason:          strings.TrimSpace(reason),
		ExpectedVersion: effVer,
	}
	paramsRaw, _ := json.Marshal(cancelReq)
	var exp64 *int64
	if effVer != nil {
		v := int64(*effVer)
		exp64 = &v
	}

	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionTaskCancel,
		TargetID:        id,
		Workspace:       ws,
		ExpectedVersion: exp64,
		Params:          paramsRaw,
	})
	if err != nil {
		// Revert speculative local cancelling indicator and reconcile latest Core truth if present.
		k.mu.Lock()
		delete(k.pendingCancels, id)
		var actErr *KanbanActionError
		if errors.As(err, &actErr) {
			outcome.Conflict = actErr.Status == http.StatusConflict
			outcome.ConflictCode = actErr.Code
			outcome.ErrorMessage = actErr.Message
			if detailTask, ok := extractTaskFromErrorDetails(actErr.Details); ok && detailTask.ID == id {
				k.reconcileTaskLocked(detailTask, nil)
			} else if prevHadCard {
				if cur, ok := k.cards[id]; ok && cur.Status == prevStatus {
					cur.Cancelling = false
					cur.ConfirmPending = false
					cur.DisplayPhase = prevPhase
					cur.StatusLabelZH = prevPhase.LabelZH()
					cur.AvailableActions = slices.Clone(prevAvail)
					k.cards[id] = cur
				}
			}
		} else if prevHadCard {
			if cur, ok := k.cards[id]; ok && cur.Status == prevStatus {
				cur.Cancelling = false
				cur.ConfirmPending = false
				cur.DisplayPhase = prevPhase
				cur.StatusLabelZH = prevPhase.LabelZH()
				cur.AvailableActions = slices.Clone(prevAvail)
				k.cards[id] = cur
			}
			outcome.ErrorMessage = err.Error()
		}
		if cur, ok := k.cards[id]; ok {
			outcome.Card = cloneKanbanCard(cur)
			outcome.FinalStatus = cur.Status
			outcome.FinalPhase = cur.DisplayPhase
		}
		k.recordAuditLocked(KanbanEventControlFast, "cancel_task", id, source, false, outcome.ErrorMessage)
		k.mu.Unlock()
		k.pushRenderedDOM()
		return outcome, err
	}

	updatedTask, dErr := decodeActionData[model.ManagedTask](resp.Data)
	if dErr != nil {
		return outcome, fmt.Errorf("kanban: decode task.cancel response: %w", dErr)
	}

	k.mu.Lock()
	delete(k.pendingCancels, id)
	k.reconcileTaskLocked(updatedTask, nil)
	card := cloneKanbanCard(k.cards[id])
	k.recordAuditLocked(KanbanEventControlFast, "cancel_task", id, source, true, fmt.Sprintf("status=%s v%d", card.Status, card.Version))
	allCards := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.Unlock()
	dark := k.effectiveDark()

	outcome.Confirmed = true
	outcome.FinalStatus = card.Status
	outcome.FinalPhase = card.DisplayPhase
	outcome.Card = card

	projTasks := make([]ViewTaskProjection, 0, len(allCards))
	for _, c := range allCards {
		projTasks = append(projTasks, ViewTaskProjection{ID: c.TaskID, Title: c.Title, Status: string(c.DisplayPhase)})
	}
	htmlDoc := k.renderHTMLWithLiveBinding(allCards, selID, k.panelDraft(), dark)
	k.updateCatalogPresentation(projTasks, htmlDoc)
	k.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
	return outcome, nil
}

// RefreshExternalTask triggers a read-only external status query for an external
// workflow card (e.g. A/42 or B/42) without re-executing writes or waking the model (V2-13).
func (k *KanbanApp) RefreshExternalTask(ctx context.Context, taskID string) (KanbanCard, error) {
	gw := k.getGateway()
	if gw == nil {
		return KanbanCard{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	if refresher, ok := extractExternalRefresher(gw); ok {
		updated, err := refresher.RefreshExternalTask(ctx, k.owner, id)
		if err != nil {
			return KanbanCard{}, err
		}
		k.mu.Lock()
		k.reconcileTaskLocked(updated, nil)
		card := cloneKanbanCard(k.cards[id])
		k.metrics.RefreshCount++
		k.recordAuditLocked(KanbanEventStateSync, "refresh_external", id, "kanban", true, card.Status)
		k.mu.Unlock()
		k.pushRenderedDOM()
		return card, nil
	}
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:   model.ActionTaskGet,
		TargetID: id,
	})
	if err != nil {
		return KanbanCard{}, err
	}
	updated, dErr := decodeActionData[model.ManagedTask](resp.Data)
	if dErr != nil {
		return KanbanCard{}, dErr
	}
	k.mu.Lock()
	k.reconcileTaskLocked(updated, nil)
	card := cloneKanbanCard(k.cards[id])
	k.metrics.RefreshCount++
	k.mu.Unlock()
	k.pushRenderedDOM()
	return card, nil
}

// VerifyPendingOp submits Core's ActionTaskVerify for a task card in needs_verification state.
func (k *KanbanApp) VerifyPendingOp(ctx context.Context, taskID string, req model.TaskExternalOpVerifyRequest) (model.TaskExternalOpVerifyResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.TaskExternalOpVerifyResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:   model.ActionTaskVerify,
		TargetID: strings.TrimSpace(taskID),
		Params:   paramsRaw,
	})
	if err != nil {
		return model.TaskExternalOpVerifyResponse{}, err
	}
	out, dErr := decodeActionData[model.TaskExternalOpVerifyResponse](resp.Data)
	if dErr != nil {
		return model.TaskExternalOpVerifyResponse{}, dErr
	}
	k.mu.Lock()
	k.reconcileTaskLocked(out.Task, nil)
	k.recordAuditLocked(KanbanEventControlFast, "verify_pending_op", taskID, "kanban", true, out.Reason)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// InspectTask fetches authoritative task + ordered attempts + pending ops + stale
// receipts via ActionTaskAttempts without mutating state or waking any model.
func (k *KanbanApp) InspectTask(ctx context.Context, taskID string) (model.TaskAttemptsResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.TaskAttemptsResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:    model.ActionTaskAttempts,
		TargetID:  id,
		Workspace: k.workspace,
	})
	if err != nil {
		return model.TaskAttemptsResponse{}, err
	}
	out, dErr := decodeActionData[model.TaskAttemptsResponse](resp.Data)
	if dErr != nil {
		return model.TaskAttemptsResponse{}, dErr
	}
	k.mu.Lock()
	if k.workspace == "" || strings.TrimSpace(out.Task.Workspace) == k.workspace {
		k.reconcileTaskLocked(out.Task, &out)
	}
	k.recordAuditLocked(KanbanEventStateSync, "inspect_task", id, "kanban", true, out.Task.Status)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// RetryTask submits Core's bounded original-combo retry via ActionTaskRetry.
func (k *KanbanApp) RetryTask(ctx context.Context, taskID string, req model.TaskRetryRequest) (model.TaskRetryResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.TaskRetryResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	k.mu.RLock()
	if card, ok := k.cards[id]; ok {
		if card.Kind == model.TaskKindExternalWorkflow {
			k.mu.RUnlock()
			return model.TaskRetryResponse{}, fmt.Errorf("%w: external workflow task %s cannot use local task.retry", ErrKanbanActionNotAllowed, id)
		}
		if strings.TrimSpace(req.ErrorText) == "" && strings.TrimSpace(card.FailureReason) != "" {
			req.ErrorText = strings.TrimSpace(card.FailureReason)
		}
	}
	k.mu.RUnlock()
	paramsRaw, _ := json.Marshal(req)
	var exp64 *int64
	if req.ExpectedVersion != nil {
		v := int64(*req.ExpectedVersion)
		exp64 = &v
	}
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionTaskRetry,
		TargetID:        id,
		Workspace:       k.workspace,
		ExpectedVersion: exp64,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.TaskRetryResponse{}, err
	}
	out, dErr := decodeActionData[model.TaskRetryResponse](resp.Data)
	if dErr != nil {
		return model.TaskRetryResponse{}, dErr
	}
	k.mu.Lock()
	k.reconcileTaskLocked(out.Task, nil)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, "retry_task", id, "kanban", out.Retried, out.BlockingReason)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// ReportTaskProgress submits progress/evidence via Core's managed ActionTaskReport.
func (k *KanbanApp) ReportTaskProgress(ctx context.Context, taskID string, req model.TaskReportRequest) (model.ManagedTask, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.ManagedTask{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	paramsRaw, _ := json.Marshal(req)
	var exp64 *int64
	if req.ExpectedVersion != nil {
		v := int64(*req.ExpectedVersion)
		exp64 = &v
	}
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionTaskReport,
		TargetID:        id,
		Workspace:       k.workspace,
		ExpectedVersion: exp64,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.ManagedTask{}, err
	}
	out, dErr := decodeActionData[model.ManagedTask](resp.Data)
	if dErr != nil {
		return model.ManagedTask{}, dErr
	}
	k.mu.Lock()
	k.reconcileTaskLocked(out, nil)
	k.recordAuditLocked(KanbanEventStateSync, "report_task", id, "kanban", true, out.ProgressNote)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// CompleteTask submits task acceptance/completion via Core's managed ActionTaskComplete.
func (k *KanbanApp) CompleteTask(ctx context.Context, taskID string, expectedVersion *int) (model.ManagedTask, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.ManagedTask{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	var exp64 *int64
	if expectedVersion != nil {
		v := int64(*expectedVersion)
		exp64 = &v
	}
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionTaskComplete,
		TargetID:        id,
		Workspace:       k.workspace,
		ExpectedVersion: exp64,
	})
	if err != nil {
		return model.ManagedTask{}, err
	}
	out, dErr := decodeActionData[model.ManagedTask](resp.Data)
	if dErr != nil {
		return model.ManagedTask{}, dErr
	}
	k.mu.Lock()
	k.reconcileTaskLocked(out, nil)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, "complete_task", id, "kanban", true, out.Status)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// RequestCrossHarnessTakeover submits Core's P2-10 ActionTaskTakeover through the card
// while keeping the exact same TaskID across attempts and forked segments.
func (k *KanbanApp) RequestCrossHarnessTakeover(ctx context.Context, taskID string, req model.TaskTakeoverRequest) (model.TaskTakeoverResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.TaskTakeoverResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:   model.ActionTaskTakeover,
		TargetID: strings.TrimSpace(taskID),
		Params:   paramsRaw,
	})
	if err != nil {
		return model.TaskTakeoverResponse{}, err
	}
	out, dErr := decodeActionData[model.TaskTakeoverResponse](resp.Data)
	if dErr != nil {
		return model.TaskTakeoverResponse{}, dErr
	}
	k.mu.Lock()
	if out.NewSegment != nil {
		k.segments[out.NewSegment.SegmentID] = *out.NewSegment
	}
	if out.Branch != nil {
		k.branches[out.Branch.Ref] = *out.Branch
	}
	k.reconcileTaskLocked(out.Task, nil)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, "task_takeover", taskID, "kanban", out.TakenOver, out.WaitingReason)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// --- Segment Viewing, Steer / --interrupt, and Owner Takeover / Release (V2-61) ---

// InspectTaskSegment performs an on-demand, read-only read of the task's active
// segment document via ActionSegmentRead. Viewing NEVER preempts, NEVER changes
// Controller, and NEVER bumps ControlVersion (sessions.md §4, V2-61).
func (k *KanbanApp) InspectTaskSegment(ctx context.Context, taskID string) (KanbanSegmentInspection, error) {
	gw := k.getGateway()
	if gw == nil {
		return KanbanSegmentInspection{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return KanbanSegmentInspection{}, err
	}
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:    model.ActionSegmentRead,
		TargetID:  segID,
		Workspace: ws,
	})
	if err != nil {
		return KanbanSegmentInspection{}, err
	}
	readResp, dErr := decodeActionData[model.SegmentViewResponse](resp.Data)
	if dErr != nil {
		return KanbanSegmentInspection{}, fmt.Errorf("kanban: decode segment.read: %w", dErr)
	}

	var brState model.BranchRefState
	if readResp.Branch != nil {
		brState = *readResp.Branch
	}

	k.mu.Lock()
	segAccepted := true
	if readResp.Segment.SegmentID != "" {
		segAccepted = k.mergeSegmentLocked(readResp.Segment)
	}
	brAccepted := false
	if brState.Ref != "" {
		brAccepted = k.mergeBranchLocked(brState)
	}
	if card, ok := k.cards[taskID]; ok && segAccepted {
		if card.ActiveSegmentID == "" || readResp.Segment.SegmentID == "" || card.ActiveSegmentID == readResp.Segment.SegmentID {
			isBranchHead := brAccepted && brState.Ref != "" && (brState.HeadSegmentID == card.ActiveSegmentID || card.ActiveSegmentID == "")
			if isBranchHead {
				if brState.ControlVersion >= card.ControlVersion || card.ControlVersion == 0 {
					card.Controller = firstNonEmptyKanban(brState.Controller, readResp.Segment.Controller, card.Controller)
					card.TakenOver = brState.TakenOver || readResp.Segment.TakenOver
					if brState.ControlVersion > card.ControlVersion {
						card.ControlVersion = brState.ControlVersion
					}
				}
				if readResp.Segment.ControlVersion > card.ControlVersion {
					card.ControlVersion = readResp.Segment.ControlVersion
				}
			} else if readResp.Segment.ControlVersion >= card.ControlVersion || card.ControlVersion == 0 {
				card.Controller = firstNonEmptyKanban(readResp.Segment.Controller, card.Controller)
				card.TakenOver = readResp.Segment.TakenOver
				if readResp.Segment.ControlVersion > card.ControlVersion {
					card.ControlVersion = readResp.Segment.ControlVersion
				}
			}
			k.cards[taskID] = card
		}
	}
	k.recordAuditLocked(KanbanEventStateSync, "inspect_segment_readonly", taskID, "kanban", true, segID)
	k.mu.Unlock()

	return KanbanSegmentInspection{
		TaskID:   taskID,
		Segment:  readResp.Segment,
		Branch:   brState,
		Messages: readResp.Messages,
		Handoff:  readResp.Handoff,
		ReadOnly: true,
	}, nil
}

// SteerTaskSegment submits soft boundary or hard (--interrupt) steering guidance
// to a task's active background segment via ActionSegmentSteer (D164, V2-61).
// Hard --interrupt distinguishes KanbanPhaseSteeringInterrupt ("打断转向中") from
// task cancellation ("正在请求取消" / "已取消") and never seals the segment or pulls
// it to foreground HEAD(main).
func (k *KanbanApp) SteerTaskSegment(
	ctx context.Context,
	taskID string,
	text string,
	interrupt bool,
	expectedControlVersion *int64,
) (model.SegmentSteerResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.SegmentSteerResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return model.SegmentSteerResponse{}, err
	}
	k.mu.RLock()
	startSteerEpoch := k.steerEpoch
	k.mu.RUnlock()

	req := model.SegmentSteerRequest{
		TargetSegmentID: segID,
		Text:            strings.TrimSpace(text),
		Interrupt:       interrupt,
		ExpectedVersion: expectedControlVersion,
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionSegmentSteer,
		TargetID:        segID,
		Workspace:       ws,
		ExpectedVersion: expectedControlVersion,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.SegmentSteerResponse{}, err
	}
	out, dErr := decodeActionData[model.SegmentSteerResponse](resp.Data)
	if dErr != nil {
		return model.SegmentSteerResponse{}, fmt.Errorf("kanban: decode segment.steer: %w", dErr)
	}

	k.mu.Lock()
	// If a newer steer event or authoritative segment refresh already updated
	// PendingSteers while this RPC was in flight at equal ControlVersion, do not
	// overwrite the newer segment/card PendingSteers count with a stale response.
	racedAtEqualVersion := false
	if existing, ok := k.segments[out.Segment.SegmentID]; ok &&
		k.steerEpoch != startSteerEpoch &&
		out.Segment.ControlVersion == existing.ControlVersion {
		racedAtEqualVersion = true
	}
	segAccepted := false
	if !racedAtEqualVersion {
		segAccepted = k.mergeSegmentLocked(out.Segment)
	}
	if segAccepted {
		k.steerEpoch++
		if card, ok := k.cards[taskID]; ok && (card.ActiveSegmentID == "" || card.ActiveSegmentID == out.Segment.SegmentID) {
			if interrupt && out.Segment.PendingSteers > 0 {
				k.steeringInterrupt[taskID] = true
			}
			card.PendingSteers = out.Segment.PendingSteers
			card.SegmentStatus = out.Segment.Status
			if interrupt && out.Segment.PendingSteers > 0 && card.Status != "completed" && card.Status != "cancelled" && card.Status != "cancelling" {
				card.SteeringInterrupt = true
				card.DisplayPhase = KanbanPhaseSteeringInterrupt
				card.StatusLabelZH = KanbanPhaseSteeringInterrupt.LabelZH()
			}
			k.cards[taskID] = card
		}
	}
	k.metrics.ImmediateControlCount++
	modeLabel := "soft"
	if interrupt {
		modeLabel = "interrupt"
	}
	k.recordAuditLocked(KanbanEventControlFast, "steer_segment_"+modeLabel, taskID, "kanban", true, segID)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// TakeoverTaskSegment executes owner versioned takeover on the task's active segment
// via ActionSegmentTakeover (V2-61). Stale expectedControlVersion is rejected by Core.
func (k *KanbanApp) TakeoverTaskSegment(
	ctx context.Context,
	taskID string,
	expectedControlVersion int64,
	controller string,
	reason string,
) (model.SegmentControlResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.SegmentControlResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	exp := expectedControlVersion
	req := model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: &exp,
		Controller:      strings.TrimSpace(controller),
		Reason:          strings.TrimSpace(reason),
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionSegmentTakeover,
		TargetID:        segID,
		Workspace:       ws,
		ExpectedVersion: &exp,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	out, dErr := decodeActionData[model.SegmentControlResponse](resp.Data)
	if dErr != nil {
		return model.SegmentControlResponse{}, fmt.Errorf("kanban: decode segment.takeover: %w", dErr)
	}

	k.mu.Lock()
	k.applySegmentControlLocked(taskID, out)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, "takeover_segment", taskID, "kanban", true, fmt.Sprintf("ctrl=%s v%d", out.Branch.Controller, out.Branch.ControlVersion))
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// SendMasterMessageToSegment writes a direct master-role message into a taken-over
// task segment via ActionSegmentMessage, preserving master's exact words (V2-61).
func (k *KanbanApp) SendMasterMessageToSegment(
	ctx context.Context,
	taskID string,
	text string,
	expectedControlVersion *int64,
) (model.SegmentMessageResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.SegmentMessageResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return model.SegmentMessageResponse{}, err
	}
	req := model.SegmentMessageRequest{
		SegmentID:       segID,
		Speaker:         model.SpeakerMaster,
		Text:            strings.TrimSpace(text),
		ExpectedVersion: expectedControlVersion,
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionSegmentMessage,
		TargetID:        segID,
		Workspace:       ws,
		ExpectedVersion: expectedControlVersion,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.SegmentMessageResponse{}, err
	}
	out, dErr := decodeActionData[model.SegmentMessageResponse](resp.Data)
	if dErr != nil {
		return model.SegmentMessageResponse{}, fmt.Errorf("kanban: decode segment.message: %w", dErr)
	}
	k.mu.Lock()
	k.segments[out.Segment.SegmentID] = out.Segment
	if out.Branch.Ref != "" {
		k.branches[out.Branch.Ref] = out.Branch
	}
	k.recordAuditLocked(KanbanEventControlFast, "master_segment_message", taskID, "kanban", true, out.Message.ID)
	k.mu.Unlock()
	return out, nil
}

// ReleaseTaskSegment hands control of a taken-over segment back to automated control
// via ActionSegmentRelease, syncing the bumped ControlVersion and updated ManagedTask
// (with master's updated requirements/progress) so the parent can resume safely (V2-61).
func (k *KanbanApp) ReleaseTaskSegment(
	ctx context.Context,
	taskID string,
	expectedControlVersion int64,
	note string,
) (model.SegmentControlResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.SegmentControlResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	exp := expectedControlVersion
	req := model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: &exp,
		Note:            strings.TrimSpace(note),
		TaskNote:        strings.TrimSpace(note),
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          model.ActionSegmentRelease,
		TargetID:        segID,
		Workspace:       ws,
		ExpectedVersion: &exp,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	out, dErr := decodeActionData[model.SegmentControlResponse](resp.Data)
	if dErr != nil {
		return model.SegmentControlResponse{}, fmt.Errorf("kanban: decode segment.release: %w", dErr)
	}

	k.mu.Lock()
	k.applySegmentControlLocked(taskID, out)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, "release_segment", taskID, "kanban", true, fmt.Sprintf("ctrl=%s v%d", out.Branch.Controller, out.Branch.ControlVersion))
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

// PauseTaskSegment pauses the task's active segment with version fencing.
func (k *KanbanApp) PauseTaskSegment(ctx context.Context, taskID string, expectedControlVersion *int64, reason string) (model.SegmentControlResponse, error) {
	return k.segmentStatusAction(ctx, taskID, model.ActionSegmentPause, expectedControlVersion, reason)
}

// ResumeTaskSegment resumes a paused task segment with version fencing.
func (k *KanbanApp) ResumeTaskSegment(ctx context.Context, taskID string, expectedControlVersion *int64) (model.SegmentControlResponse, error) {
	return k.segmentStatusAction(ctx, taskID, model.ActionSegmentResume, expectedControlVersion, "")
}

func (k *KanbanApp) segmentStatusAction(ctx context.Context, taskID string, action model.ActionName, expectedControlVersion *int64, reason string) (model.SegmentControlResponse, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.SegmentControlResponse{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	segID, ws, err := k.resolveTaskSegment(taskID)
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	req := model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: expectedControlVersion,
		Reason:          strings.TrimSpace(reason),
	}
	paramsRaw, _ := json.Marshal(req)
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action:          action,
		TargetID:        segID,
		Workspace:       ws,
		ExpectedVersion: expectedControlVersion,
		Params:          paramsRaw,
	})
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	out, dErr := decodeActionData[model.SegmentControlResponse](resp.Data)
	if dErr != nil {
		return model.SegmentControlResponse{}, dErr
	}
	k.mu.Lock()
	k.applySegmentControlLocked(taskID, out)
	k.metrics.ImmediateControlCount++
	k.recordAuditLocked(KanbanEventControlFast, string(action), taskID, "kanban", true, segID)
	k.mu.Unlock()
	k.pushRenderedDOM()
	return out, nil
}

func (k *KanbanApp) applySegmentControlLocked(taskID string, out model.SegmentControlResponse) {
	segAccepted := true
	if out.Segment.SegmentID != "" {
		segAccepted = k.mergeSegmentLocked(out.Segment)
	}
	brAccepted := false
	if out.Branch.Ref != "" {
		brAccepted = k.mergeBranchLocked(out.Branch)
	}
	if out.Task != nil {
		k.reconcileTaskLocked(*out.Task, nil)
	}
	card, ok := k.cards[taskID]
	if !ok {
		return
	}
	// Never overwrite a newer card state from a rejected/stale segment response
	// or from a response targeting an old segment after ActiveSegmentID moved.
	if out.Segment.SegmentID != "" {
		if !segAccepted {
			return
		}
		if card.ActiveSegmentID != "" && card.ActiveSegmentID != out.Segment.SegmentID {
			return
		}
		if out.Segment.ControlVersion > 0 && card.ControlVersion > 0 && out.Segment.ControlVersion < card.ControlVersion {
			return
		}
	}
	isBranchHead := brAccepted && out.Branch.Ref != "" && (out.Branch.HeadSegmentID == card.ActiveSegmentID || card.ActiveSegmentID == "")
	if isBranchHead {
		if out.Branch.ControlVersion > 0 && card.ControlVersion > 0 && out.Branch.ControlVersion < card.ControlVersion {
			return
		}
		card.Controller = firstNonEmptyKanban(out.Branch.Controller, out.Segment.Controller, card.Controller)
		card.TakenOver = out.Branch.TakenOver || out.Segment.TakenOver
		if out.Branch.ControlVersion > card.ControlVersion {
			card.ControlVersion = out.Branch.ControlVersion
		}
		if out.Segment.ControlVersion > card.ControlVersion {
			card.ControlVersion = out.Segment.ControlVersion
		}
	} else {
		card.Controller = firstNonEmptyKanban(out.Segment.Controller, card.Controller)
		card.TakenOver = out.Segment.TakenOver
		if out.Segment.ControlVersion > card.ControlVersion || card.ControlVersion == 0 {
			if out.Segment.ControlVersion > 0 {
				card.ControlVersion = out.Segment.ControlVersion
			}
		}
	}
	if out.Segment.Status != "" {
		card.SegmentStatus = out.Segment.Status
	}
	card.SegmentActions = computeSegmentActions(model.ManagedTask{
		ID:        card.TaskID,
		Kind:      card.Kind,
		SegmentID: card.ActiveSegmentID,
		Status:    card.Status,
	}, out.Segment, out.Segment.SegmentID != "", card.TakenOver)
	k.cards[taskID] = card
}

func (k *KanbanApp) resolveTaskSegment(taskID string) (string, string, error) {
	id := strings.TrimSpace(taskID)
	k.mu.RLock()
	card, ok := k.cards[id]
	k.mu.RUnlock()
	if !ok {
		return "", "", fmt.Errorf("%w: %s", ErrKanbanTaskNotFound, id)
	}
	if strings.TrimSpace(card.ActiveSegmentID) == "" {
		return "", "", fmt.Errorf("%w: task %s has no backing segment", ErrKanbanActionNotAllowed, id)
	}
	return card.ActiveSegmentID, card.Workspace, nil
}

// --- Event-Class Separation Helpers (V2-16) ---

// RecordLocalEdit updates only the Kanban panel's local filter/note draft.
// Strictly zero Core writes and zero model wakes (V2-16).
func (k *KanbanApp) RecordLocalEdit(draft string) error {
	if err := k.sidebar.SetPanelDraft(k.appID, draft); err != nil {
		return err
	}
	k.mu.Lock()
	k.metrics.LocalEditCount++
	k.recordAuditLocked(KanbanEventLocalUI, "local_edit", "", "kanban", true, "zero_core_write; zero_wake")
	k.mu.Unlock()
	return nil
}

// RecordDocSave refreshes only the relevant view and state projection without
// waking the model (V2-16).
func (k *KanbanApp) RecordDocSave(ctx context.Context, dark bool) (*SideAppSnapshot, error) {
	snap, err := k.Refresh(ctx, dark)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.metrics.DocSaveCount++
	k.recordAuditLocked(KanbanEventStateSync, "doc_save_refresh", "", "kanban", true, "view_state_only; zero_wake")
	k.mu.Unlock()
	return snap, nil
}

// SubmitAgreementRevision records a standing agreement revision through Core's
// managed ActionAgreementAdd gateway. Core marks next-turn rotation with zero
// immediate model wake (V2-16).
func (k *KanbanApp) SubmitAgreementRevision(ctx context.Context, sourceMsgID, text string) (model.Agreement, error) {
	gw := k.getGateway()
	if gw == nil {
		return model.Agreement{}, ErrKanbanGatewayUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	paramsRaw, _ := json.Marshal(model.AgreementAddRequest{
		Text:        strings.TrimSpace(text),
		SourceMsgID: strings.TrimSpace(sourceMsgID),
	})
	resp, err := k.invokeCoreAction(ctx, model.ActionInvokeRequest{
		Action: model.ActionAgreementAdd,
		Params: paramsRaw,
	})
	if err != nil {
		return model.Agreement{}, err
	}
	ag, dErr := decodeActionData[model.Agreement](resp.Data)
	if dErr != nil {
		return model.Agreement{}, dErr
	}
	k.mu.Lock()
	k.metrics.AgreementRevCount++
	k.recordAuditLocked(KanbanEventNextTurn, "agreement_revision", ag.ID, "kanban", true, "effective_next_turn; zero_immediate_wake")
	k.mu.Unlock()
	return ag, nil
}

// --- Real P2-10 Task Failure Summary Reflex Plan Builder (V2-77) ---

// BuildRealTaskFailureSummaryPlan returns a deterministic PTC reflex plan that
// queries real Core P2-10 tasks via ActionTaskList, filters failed/blocked/waiting
// tasks, and groups counts by failure_reason with zero model inference (V2-77).
func BuildRealTaskFailureSummaryPlan(workspace string) model.TemporaryReflexRequest {
	ws := strings.TrimSpace(workspace)
	params := map[string]any{}
	if ws != "" {
		params["workspace"] = ws
	}
	paramsRaw, _ := json.Marshal(params)
	return model.TemporaryReflexRequest{
		Mode:      model.ReflexModePTC,
		Workspace: ws,
		Steps: []model.ReflexStep{
			{
				ID:        "list_tasks",
				Kind:      model.ReflexStepKindAction,
				Op:        model.ActionTaskList,
				Workspace: ws,
				Params:    paramsRaw,
			},
			{
				ID:        "summarize_failures",
				Kind:      model.ReflexStepKindTransform,
				DependsOn: []string{"list_tasks"},
				Transform: &model.ReflexTransformSpec{
					From: "list_tasks",
					Filter: &model.ReflexFilter{
						Field:  "status",
						Op:     "in",
						Values: []string{"failed", "blocked", "waiting_judge", "needs_verification"},
					},
					GroupBy:      "failure_reason",
					UnknownLabel: "未知",
					SummaryOnly:  true,
				},
			},
		},
	}
}

// --- WebView Interactive Command Bridge & Live Event Subscription ---

// KanbanViewCommand represents an interactive button/action message sent from
// the Kanban WebView page through the host-validated channel envelope.
type KanbanViewCommand struct {
	ViewID                 string `json:"view_id"`
	NavEpoch               uint64 `json:"nav_epoch"`
	Origin                 string `json:"origin"`
	ChannelToken           string `json:"channel_token"`
	Action                 string `json:"action"` // select|refresh|cancel|refresh_external|verify|inspect_segment|steer_soft|steer_interrupt|takeover_segment|release_segment|master_message|pause_segment|resume_segment
	TaskID                 string `json:"task_id,omitempty"`
	ExpectedVersion        *int   `json:"expected_version,omitempty"`
	ExpectedControlVersion *int64 `json:"expected_control_version,omitempty"`
	Controller             string `json:"controller,omitempty"`
	Text                   string `json:"text,omitempty"`
	Reason                 string `json:"reason,omitempty"`
}

// HandleViewCommand validates the Kanban WebView's live ViewBinding
// (ViewID, NavEpoch, ChannelToken, Origin, Revoked) and dispatches interactive
// Kanban actions through Core's managed action gateway (apps.md §5, V2-07, V2-20, V2-61).
func (k *KanbanApp) HandleViewCommand(ctx context.Context, cmd KanbanViewCommand) (any, error) {
	act := strings.TrimSpace(cmd.Action)
	if IsPrivilegedForbiddenAction(ViewAction(act)) {
		return nil, ErrViewPrivilegedForbidden
	}

	binding, ok := k.sidebar.BindingForViewID(cmd.ViewID)
	if !ok || binding.Revoked || binding.AppID != k.appID {
		return nil, ErrViewChannelRevoked
	}
	if cmd.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(cmd.ChannelToken, binding.ChannelToken) {
		return nil, ErrViewChannelRevoked
	}
	normOrigin, valid := NormalizeOrigin(cmd.Origin)
	if !valid || normOrigin != binding.Origin || normOrigin != k.origin {
		return nil, ErrViewOriginMismatch
	}

	cmdReason := firstNonEmptyKanban(cmd.Reason, cmd.Text)
	cmdNote := firstNonEmptyKanban(cmd.Text, cmd.Reason)

	switch act {
	case "select":
		return k.SelectCard(cmd.TaskID)
	case "inspect":
		return k.InspectTask(ctx, cmd.TaskID)
	case "refresh":
		if id := strings.TrimSpace(cmd.TaskID); id != "" {
			if card, exists := k.Card(id); exists && card.Kind == model.TaskKindExternalWorkflow {
				return k.RefreshExternalTask(ctx, id)
			}
		}
		return k.Refresh(ctx, k.effectiveDark())
	case "cancel":
		return k.CancelTaskFromKanban(ctx, cmd.TaskID, cmd.ExpectedVersion, cmdReason)
	case "refresh_external":
		return k.RefreshExternalTask(ctx, cmd.TaskID)
	case "verify":
		if card, exists := k.Card(cmd.TaskID); exists && len(card.PendingOps) == 0 && card.ExternalRef != nil {
			return k.RefreshExternalTask(ctx, cmd.TaskID)
		}
		return k.VerifyPendingOp(ctx, cmd.TaskID, model.TaskExternalOpVerifyRequest{
			UseRemoteVerifier: true,
			ExpectedVersion:   cmd.ExpectedVersion,
		})
	case "retry":
		return k.RetryTask(ctx, cmd.TaskID, model.TaskRetryRequest{
			ErrorText:       cmdReason,
			ExpectedVersion: cmd.ExpectedVersion,
		})
	case "takeover", "cross_harness_takeover":
		return k.RequestCrossHarnessTakeover(ctx, cmd.TaskID, model.TaskTakeoverRequest{
			Reason:          cmdReason,
			ExpectedVersion: cmd.ExpectedVersion,
		})
	case "report":
		return k.ReportTaskProgress(ctx, cmd.TaskID, model.TaskReportRequest{
			ProgressNote:    strings.TrimSpace(cmd.Text),
			Evidence:        strings.TrimSpace(cmd.Reason),
			ExpectedVersion: cmd.ExpectedVersion,
		})
	case "complete":
		return k.CompleteTask(ctx, cmd.TaskID, cmd.ExpectedVersion)
	case "view_segment", "inspect_segment":
		return k.InspectTaskSegment(ctx, cmd.TaskID)
	case "steer_soft":
		return k.SteerTaskSegment(ctx, cmd.TaskID, cmd.Text, false, cmd.ExpectedControlVersion)
	case "steer_interrupt":
		return k.SteerTaskSegment(ctx, cmd.TaskID, cmd.Text, true, cmd.ExpectedControlVersion)
	case "takeover_segment":
		var exp int64
		if cmd.ExpectedControlVersion != nil {
			exp = *cmd.ExpectedControlVersion
		}
		return k.TakeoverTaskSegment(ctx, cmd.TaskID, exp, cmd.Controller, cmdReason)
	case "release_segment":
		var exp int64
		if cmd.ExpectedControlVersion != nil {
			exp = *cmd.ExpectedControlVersion
		}
		return k.ReleaseTaskSegment(ctx, cmd.TaskID, exp, cmdNote)
	case "master_message":
		return k.SendMasterMessageToSegment(ctx, cmd.TaskID, cmd.Text, cmd.ExpectedControlVersion)
	case "pause_segment":
		return k.PauseTaskSegment(ctx, cmd.TaskID, cmd.ExpectedControlVersion, cmdReason)
	case "resume_segment":
		return k.ResumeTaskSegment(ctx, cmd.TaskID, cmd.ExpectedControlVersion)
	default:
		return nil, fmt.Errorf("%w: %s", ErrViewActionForbidden, act)
	}
}

// HandleNativeWebViewMessage is the desktop mygo RPC entry point invoked by
// window.mygo.call('dorothyKanban.Dispatch', ...). It verifies that callerPage
// belongs strictly to the live mounted built-in system Kanban WebView, validates
// (ViewID, NavEpoch, Origin), injects the host-side ChannelToken (never exposed
// to HTML/JS), and dispatches through HandleViewCommand.
func (k *KanbanApp) HandleNativeWebViewMessage(ctx context.Context, rawJSON string, callerPage *mygo.Page) (string, error) {
	var cmd KanbanViewCommand
	if err := json.Unmarshal([]byte(rawJSON), &cmd); err != nil {
		return "", fmt.Errorf("kanban: decode native command: %w", err)
	}
	if IsPrivilegedForbiddenAction(ViewAction(strings.TrimSpace(cmd.Action))) {
		return "", ErrViewPrivilegedForbidden
	}
	binding, err := k.verifyKanbanNativePage(cmd.ViewID, callerPage)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cmd.ViewID) == "" || cmd.ViewID != binding.ViewID || cmd.NavEpoch != binding.NavEpoch {
		return "", ErrViewChannelRevoked
	}
	normOrigin, valid := NormalizeOrigin(cmd.Origin)
	if !valid || normOrigin != binding.Origin || normOrigin != k.origin {
		return "", ErrViewOriginMismatch
	}
	// Populate secret ChannelToken strictly host-side; page DOM never holds it.
	cmd.ChannelToken = binding.ChannelToken
	var (
		res any
	)
	if isDeliverablesAction(cmd.Action) {
		d := k.Deliverables()
		if d == nil {
			return "", ErrDeliverableNotOpen
		}
		var dCmd DeliverablesViewCommand
		if err := json.Unmarshal([]byte(rawJSON), &dCmd); err != nil {
			return "", fmt.Errorf("kanban deliverables: decode native command: %w", err)
		}
		dCmd.ChannelToken = binding.ChannelToken
		res, err = d.HandleViewCommand(ctx, dCmd)
	} else {
		res, err = k.HandleViewCommand(ctx, cmd)
	}
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(struct {
		OK   bool `json:"ok"`
		Data any  `json:"data,omitempty"`
	}{
		OK:   true,
		Data: res,
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (k *KanbanApp) verifyKanbanNativePage(viewID string, callerPage *mygo.Page) (ViewBinding, error) {
	if callerPage == nil {
		return ViewBinding{}, fmt.Errorf("%w: missing native webview caller page", ErrUntrustedSystemClaim)
	}
	if k.sidebar == nil {
		return ViewBinding{}, ErrKanbanViewNotOpen
	}
	k.sidebar.mu.Lock()
	defer k.sidebar.mu.Unlock()
	panel, ok := k.sidebar.panels[k.appID]
	if !ok || panel == nil || panel.Binding.Revoked {
		return ViewBinding{}, ErrViewChannelRevoked
	}
	if panel.Descriptor.Trust != AppTrustSystem || panel.Descriptor.AppID != k.appID {
		return ViewBinding{}, ErrUntrustedSystemClaim
	}
	if strings.TrimSpace(viewID) != "" && panel.Binding.ViewID != strings.TrimSpace(viewID) {
		return ViewBinding{}, ErrViewChannelRevoked
	}
	if panel.instance == nil || panel.instance.IsDestroyed() {
		return ViewBinding{}, ErrViewChannelRevoked
	}
	wv, ok := panel.instance.NativeView().(*mygo.WebView)
	if !ok || wv == nil || wv.Page() != callerPage {
		return ViewBinding{}, fmt.Errorf("%w: native caller page does not match active system kanban webview", ErrUntrustedSystemClaim)
	}
	return panel.Binding.Clone(), nil
}

// SubscribeToCore attaches KanbanApp to a live CoreBridge event stream so task,
// segment, and control updates automatically reconcile and push to the mounted
// Kanban WebView DOM until stop() is called or ctx is cancelled.
func (k *KanbanApp) SubscribeToCore(ctx context.Context, bridge CoreBridge) func() {
	if bridge == nil {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	evCh, unsub := bridge.Subscribe()
	done := make(chan struct{})
	var once sync.Once
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				k.ApplyEvent(ev)
			}
		}
	}()
	return func() {
		once.Do(func() {
			close(done)
			if unsub != nil {
				unsub()
			}
		})
	}
}

func (k *KanbanApp) pushRenderedDOM() {
	if d := k.Deliverables(); d != nil && d.IsDeliverablesSubViewActive() {
		d.pushDeliverablesDOM()
		return
	}
	k.mu.RLock()
	cards := k.cardsSliceLocked()
	selID := k.selectedTaskID
	k.mu.RUnlock()
	dark := k.effectiveDark()

	projTasks := make([]ViewTaskProjection, 0, len(cards))
	for _, c := range cards {
		projTasks = append(projTasks, ViewTaskProjection{
			ID:     c.TaskID,
			Title:  c.Title,
			Status: string(c.DisplayPhase),
		})
	}
	htmlDoc := k.renderHTMLWithLiveBinding(cards, selID, k.panelDraft(), dark)
	k.updateCatalogPresentation(projTasks, htmlDoc)
	k.syncLivePanelGrantsAndHTML(projTasks, htmlDoc, true)
}

// --- Internal channel & decoding helpers ---

func (k *KanbanApp) requireLiveViewChannel(taskID string) error {
	binding, ok := k.sidebar.BindingFor(k.appID)
	if !ok {
		return ErrKanbanViewNotOpen
	}
	if binding.Revoked {
		return ErrViewChannelRevoked
	}
	normOrigin, valid := NormalizeOrigin(binding.Origin)
	if !valid || normOrigin != k.origin {
		return ErrViewOriginMismatch
	}
	// Ensure the task exists in Kanban's granted objects or refresh grants if already synced.
	id := strings.TrimSpace(taskID)
	if id != "" && !binding.GrantedObjects[id] {
		k.mu.RLock()
		_, known := k.cards[id]
		k.mu.RUnlock()
		if !known {
			return ErrViewObjectForbidden
		}
	}
	return nil
}

func decodeActionData[T any](data any) (T, error) {
	var zero T
	if data == nil {
		return zero, nil
	}
	if direct, ok := data.(T); ok {
		return direct, nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return zero, err
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, err
	}
	return out, nil
}

func extractTaskFromErrorDetails(details any) (model.ManagedTask, bool) {
	if details == nil {
		return model.ManagedTask{}, false
	}
	if t, ok := details.(model.ManagedTask); ok && t.ID != "" {
		return t, true
	}
	if vc, ok := details.(model.VersionConflictDetail); ok && vc.Current != nil {
		if t, err := decodeActionData[model.ManagedTask](vc.Current); err == nil && t.ID != "" {
			return t, true
		}
	}
	// HTTP JSON path: check for nested "current" (VersionConflictDetail) or direct ManagedTask.
	if m, ok := details.(map[string]any); ok {
		if cur, hasCur := m["current"]; hasCur {
			if t, err := decodeActionData[model.ManagedTask](cur); err == nil && t.ID != "" {
				return t, true
			}
		}
	}
	if t, err := decodeActionData[model.ManagedTask](details); err == nil && t.ID != "" {
		return t, true
	}
	return model.ManagedTask{}, false
}

func firstNonEmptyKanban(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
