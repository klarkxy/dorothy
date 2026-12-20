package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dorothy/internal/capability"
	"dorothy/internal/model"
)

const (
	// TSBridgeProtocolVersion is the explicit wire contract version negotiated via
	// bridge.handshake between an external page and Dorothy's host container (P2-17).
	TSBridgeProtocolVersion = "1.0"

	DefaultBridgeMaxRequestBytes  = 64 * 1024  // 64 KiB
	HardBridgeMaxRequestBytes     = 128 * 1024 // 128 KiB
	DefaultBridgeMaxResponseBytes = 256 * 1024 // 256 KiB
	HardBridgeMaxResponseBytes    = 512 * 1024 // 512 KiB
	DefaultBridgeTimeout          = 10 * time.Second
	HardBridgeTimeout             = 30 * time.Second
	maxBridgeAuditEntries         = 256
	maxContextSummaryAnchorRunes  = 160
)

// BridgeMethod identifies one of the 5 minimal optional TS Bridge capabilities
// from plan/p2-app-runtime/ts-bridge.md §1, plus explicit version handshake.
type BridgeMethod string

const (
	BridgeMethodHandshake      BridgeMethod = "bridge.handshake"
	BridgeMethodUIGetTheme     BridgeMethod = "ui.getTheme"
	BridgeMethodUIOpenApp      BridgeMethod = "ui.openApp"
	BridgeMethodToolsCall      BridgeMethod = "tools.call"
	BridgeMethodContextProvide BridgeMethod = "context.provide"
	BridgeMethodChatAttach     BridgeMethod = "chat.attach"
)

// IsAllowedBridgeMethod reports whether m is one of the 5 minimal optional
// methods in ts-bridge.md §1. All other methods (config.set, ipc.token,
// queue.write, shell.exec, memory.*, agent.*, views.list, etc.) are forbidden.
func IsAllowedBridgeMethod(m BridgeMethod) bool {
	switch m {
	case BridgeMethodUIGetTheme,
		BridgeMethodUIOpenApp,
		BridgeMethodToolsCall,
		BridgeMethodContextProvide,
		BridgeMethodChatAttach:
		return true
	default:
		return false
	}
}

// BridgeStatus classifies host responses strictly according to ts-bridge.md §3.3.
type BridgeStatus string

const (
	BridgeStatusOK               BridgeStatus = "ok"
	BridgeStatusUnavailable      BridgeStatus = "capability_unavailable"
	BridgeStatusDenied           BridgeStatus = "denied"
	BridgeStatusStaleTarget      BridgeStatus = "stale_target"
	BridgeStatusTimeout          BridgeStatus = "timeout"
	BridgeStatusUnknownOutcome   BridgeStatus = "unknown_outcome"
	BridgeStatusPayloadTooLarge  BridgeStatus = "payload_too_large"
	BridgeStatusDuplicateSkipped BridgeStatus = "duplicate_skipped"
	BridgeStatusInvalidRequest   BridgeStatus = "invalid_request"
)

// TSBridgeGrant defines the minimal, per-view capabilities explicitly granted
// by the host to a single external page instance (V2-07, V2-24, ts-bridge.md).
// External pages have NO grant by default (bridge disabled, page still renders).
type TSBridgeGrant struct {
	ViewID           string
	AppID            string
	Origin           string
	Workspace        string
	Enabled          bool
	Revoked          bool
	AllowedMethods   map[BridgeMethod]bool
	AllowedOpenApps  map[string]bool
	AllowedTools     map[string]bool // "connection/operation"
	AllowWrite       bool
	AllowedObjects   map[string]bool
	MaxRequestBytes  int
	MaxResponseBytes int
	Timeout          time.Duration
}

func (g TSBridgeGrant) clone() TSBridgeGrant {
	out := g
	if len(g.AllowedMethods) > 0 {
		out.AllowedMethods = make(map[BridgeMethod]bool, len(g.AllowedMethods))
		for k, v := range g.AllowedMethods {
			out.AllowedMethods[k] = v
		}
	}
	if len(g.AllowedOpenApps) > 0 {
		out.AllowedOpenApps = make(map[string]bool, len(g.AllowedOpenApps))
		for k, v := range g.AllowedOpenApps {
			out.AllowedOpenApps[k] = v
		}
	}
	if len(g.AllowedTools) > 0 {
		out.AllowedTools = make(map[string]bool, len(g.AllowedTools))
		for k, v := range g.AllowedTools {
			out.AllowedTools[k] = v
		}
	}
	if len(g.AllowedObjects) > 0 {
		out.AllowedObjects = make(map[string]bool, len(g.AllowedObjects))
		for k, v := range g.AllowedObjects {
			out.AllowedObjects[k] = v
		}
	}
	return out
}

func (g TSBridgeGrant) effectiveMaxRequestBytes() int {
	if g.MaxRequestBytes <= 0 {
		return DefaultBridgeMaxRequestBytes
	}
	if g.MaxRequestBytes > HardBridgeMaxRequestBytes {
		return HardBridgeMaxRequestBytes
	}
	return g.MaxRequestBytes
}

func (g TSBridgeGrant) effectiveMaxResponseBytes() int {
	if g.MaxResponseBytes <= 0 {
		return DefaultBridgeMaxResponseBytes
	}
	if g.MaxResponseBytes > HardBridgeMaxResponseBytes {
		return HardBridgeMaxResponseBytes
	}
	return g.MaxResponseBytes
}

func (g TSBridgeGrant) effectiveTimeout() time.Duration {
	if g.Timeout <= 0 {
		return DefaultBridgeTimeout
	}
	if g.Timeout > HardBridgeTimeout {
		return HardBridgeTimeout
	}
	return g.Timeout
}

func (g TSBridgeGrant) grantedMethodList() []BridgeMethod {
	if !g.Enabled || g.Revoked {
		return nil
	}
	out := make([]BridgeMethod, 0, len(g.AllowedMethods))
	for m, ok := range g.AllowedMethods {
		if ok && IsAllowedBridgeMethod(m) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// BridgeRequest is the authenticated postMessage / window.__dorothyBridge
// request envelope verified by the host on every call (V2-07, V2-24).
type BridgeRequest struct {
	ProtocolVersion   string          `json:"protocol_version"`
	RequestID         string          `json:"request_id"`
	ViewID            string          `json:"view_id"`
	NavEpoch          uint64          `json:"nav_epoch"`
	Origin            string          `json:"origin"`
	ChannelToken      string          `json:"channel_token"`
	Method            BridgeMethod    `json:"method"`
	Params            json.RawMessage `json:"params,omitempty"`
	StandardRequestID string          `json:"standard_request_id,omitempty"`
}

// BridgeResponse is the host-signed response envelope returned over the bridge.
type BridgeResponse struct {
	ProtocolVersion string       `json:"protocol_version"`
	RequestID       string       `json:"request_id"`
	ViewID          string       `json:"view_id,omitempty"`
	NavEpoch        uint64       `json:"nav_epoch,omitempty"`
	Status          BridgeStatus `json:"status"`
	Code            string       `json:"code,omitempty"`
	Error           string       `json:"error,omitempty"`
	Data            any          `json:"data,omitempty"`
	WokeModel       bool         `json:"woke_model"`
}

// BridgeThemeInfo is the minimal theme projection returned by `ui.getTheme()`.
// Strictly excludes full AppConfig, IPC endpoints, credentials, and harness settings.
type BridgeThemeInfo struct {
	Theme      string `json:"theme"`
	Dark       bool   `json:"dark"`
	FontSize   int    `json:"font_size"`
	FontFamily string `json:"font_family"`
}

// BridgeHandshakeInfo is returned by `bridge.handshake` for explicit version
// and capability negotiation.
type BridgeHandshakeInfo struct {
	ProtocolVersion  string         `json:"protocol_version"`
	ViewID           string         `json:"view_id"`
	NavEpoch         uint64         `json:"nav_epoch"`
	Origin           string         `json:"origin"`
	GrantedMethods   []BridgeMethod `json:"granted_methods"`
	MaxRequestBytes  int            `json:"max_request_bytes"`
	MaxResponseBytes int            `json:"max_response_bytes"`
	TimeoutMS        int64          `json:"timeout_ms"`
}

// BridgeOpenAppParams is the request payload for `ui.openApp(target, params)`.
type BridgeOpenAppParams struct {
	TargetAppID string            `json:"target_app_id"`
	ObjectRef   string            `json:"object_ref,omitempty"`
	Params      map[string]string `json:"params,omitempty"`
}

// BridgeToolCallParams is the request payload for `tools.call(connection, operation, input)`.
type BridgeToolCallParams struct {
	Connection        string         `json:"connection"`
	Operation         string         `json:"operation"`
	Input             map[string]any `json:"input,omitempty"`
	ObjectRef         string         `json:"object_ref,omitempty"`
	ExpectedRevision  string         `json:"expected_revision,omitempty"`
	StandardRequestID string         `json:"standard_request_id,omitempty"`
}

// BridgeChatAttachParams is the request payload for `chat.attach(content)` (V2-25).
type BridgeChatAttachParams struct {
	ID        string `json:"id,omitempty"`
	Title     string `json:"title,omitempty"`
	Preview   string `json:"preview,omitempty"`
	Content   string `json:"content"`
	ObjectRef string `json:"object_ref,omitempty"`
}

// ContextQueryKind enumerates on-demand query kinds in ts-bridge.md §2.
type ContextQueryKind string

const (
	ContextQuerySummary   ContextQueryKind = "summary"
	ContextQuerySelection ContextQueryKind = "selection"
)

// ContextQueryRequest is dispatched by Dorothy to a view's `context.provide`
// callback only when explicitly needed for a master request (ts-bridge.md §2).
type ContextQueryRequest struct {
	Kind      ContextQueryKind `json:"kind"`
	Object    string           `json:"object,omitempty"`
	Revision  string           `json:"revision,omitempty"`
	Selection string           `json:"selection,omitempty"`
}

// ContextQueryResponse is the structured reply returned by an in-page
// `context.provide` handler (`ok`, `unavailable`, `unsupported`, `stale`).
type ContextQueryResponse struct {
	Status    string `json:"status"`
	Object    string `json:"object,omitempty"`
	Revision  string `json:"revision,omitempty"`
	Selection string `json:"selection,omitempty"`
	Dirty     bool   `json:"dirty,omitempty"`
	Text      string `json:"text,omitempty"`
}

// ContextProviderFunc is an in-page read-only callback registered via `context.provide`.
type ContextProviderFunc func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error)

type registeredContextProvider struct {
	providerID string
	viewID     string
	navEpoch   uint64
	origin     string
	handler    ContextProviderFunc
	disposed   bool
}

// BridgeAuditEntry records every allowed or rejected TS Bridge call without
// ever storing ChannelToken values or host credentials.
type BridgeAuditEntry struct {
	Timestamp time.Time    `json:"timestamp"`
	RequestID string       `json:"request_id"`
	ViewID    string       `json:"view_id"`
	NavEpoch  uint64       `json:"nav_epoch"`
	Origin    string       `json:"origin"`
	Method    BridgeMethod `json:"method"`
	Target    string       `json:"target,omitempty"`
	Status    BridgeStatus `json:"status"`
	Code      string       `json:"code,omitempty"`
	Allowed   bool         `json:"allowed"`
}

// TSBridgeHostOptions configures the optional thin TS Bridge host gateway.
type TSBridgeHostOptions struct {
	Sidebar     *SidebarManager
	State       *State
	Caps        *capability.Manager
	MCPApps     *MCPAppHost
	CoreInvoker CapabilityActionInvoker
	CoreGrants  CoreViewGrantManager
	ThemeGetter func() BridgeThemeInfo
	SnapshotFn  func() (ViewSnapshotProjection, bool)
	Now         func() time.Time
}

// TSBridgeHost enforces host-side authentication, origin/epoch/token checks,
// minimal capability whitelisting, payload/timeout caps, and immediate lifecycle
// revocation for optional external page JS/TS bridge calls (V2-07, V2-24, V2-25).
type TSBridgeHost struct {
	mu               sync.Mutex
	sidebar          *SidebarManager
	state            *State
	caps             *capability.Manager
	mcpApps          *MCPAppHost
	coreInvoker      CapabilityActionInvoker
	coreGrants       CoreViewGrantManager
	themeGetter      func() BridgeThemeInfo
	snapshotFn       func() (ViewSnapshotProjection, bool)
	nowFn            func() time.Time
	grants           map[string]*TSBridgeGrant // viewID -> grant
	coreViewGrants   map[string]CoreViewGrant  // viewID -> Core AuthRegistry grant
	contextProviders map[string]*registeredContextProvider
	handledRequests  map[string]standardChannelRecord
	auditLog         []BridgeAuditEntry
	nextProviderSeq  uint64
}

// NewTSBridgeHost creates a host-side TS Bridge gateway bound to SidebarManager's
// lifecycle events so navigation, reload, crash, or close immediately revokes
// grants and disposes `context.provide` handlers.
func NewTSBridgeHost(opts TSBridgeHostOptions) *TSBridgeHost {
	h := &TSBridgeHost{
		sidebar:          opts.Sidebar,
		state:            opts.State,
		caps:             opts.Caps,
		mcpApps:          opts.MCPApps,
		coreInvoker:      opts.CoreInvoker,
		coreGrants:       opts.CoreGrants,
		themeGetter:      opts.ThemeGetter,
		snapshotFn:       opts.SnapshotFn,
		nowFn:            opts.Now,
		grants:           make(map[string]*TSBridgeGrant),
		coreViewGrants:   make(map[string]CoreViewGrant),
		contextProviders: make(map[string]*registeredContextProvider),
		handledRequests:  make(map[string]standardChannelRecord),
	}
	if h.nowFn == nil {
		h.nowFn = time.Now
	}
	if h.sidebar != nil {
		h.sidebar.AddLifecycleListener(func(event, viewID, appID string, epoch uint64) {
			h.onSidebarLifecycle(event, viewID, appID, epoch)
		})
	}
	return h
}

func (h *TSBridgeHost) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *TSBridgeHost) onSidebarLifecycle(event, viewID, _ string, _ uint64) {
	vid := strings.TrimSpace(viewID)
	if vid == "" {
		return
	}
	var tokenToRevoke string
	var mgr CoreViewGrantManager

	h.mu.Lock()
	// Dispose any registered context.provide callback on every navigation, refresh, crash, or close.
	if prov, ok := h.contextProviders[vid]; ok && prov != nil {
		prov.disposed = true
		delete(h.contextProviders, vid)
	}
	// Permanently revoke the view's bridge grant on origin change, render crash, or close (V2-07, V2-24).
	if event == "origin_changed" || event == "crash" || event == "close" {
		if g, ok := h.grants[vid]; ok && g != nil {
			g.Revoked = true
			g.Enabled = false
			g.AllowedMethods = nil
			g.AllowedTools = nil
			g.AllowedOpenApps = nil
			g.AllowedObjects = nil
		}
		if cg, ok := h.coreViewGrants[vid]; ok {
			tokenToRevoke = cg.Token
			mgr = h.coreGrants
			delete(h.coreViewGrants, vid)
		}
	}
	h.mu.Unlock()

	if mgr != nil && tokenToRevoke != "" {
		mgr.RevokeViewGrant(tokenToRevoke)
	}
}

// ConfigureViewGrant explicitly grants minimal TS Bridge capabilities to a live
// external view. System origins (`dorothy-app://`) and unlisted/privileged methods
// are rejected so grants can never escalate privileges (V2-07, V2-24).
func (h *TSBridgeHost) ConfigureViewGrant(grant TSBridgeGrant) error {
	vid := strings.TrimSpace(grant.ViewID)
	if vid == "" {
		return errors.New("view_id is required")
	}
	if h.sidebar == nil {
		return errors.New("sidebar manager is not configured")
	}
	binding, ok := h.sidebar.BindingForViewID(vid)
	if !ok || binding.Revoked {
		return ErrViewChannelRevoked
	}
	if binding.Trust == AppTrustSystem || strings.HasPrefix(binding.Origin, "dorothy-app://") {
		return ErrUntrustedSystemClaim
	}
	normOrigin := binding.Origin
	if strings.TrimSpace(grant.Origin) != "" {
		parsed, valid := NormalizeOrigin(grant.Origin)
		if !valid || parsed != binding.Origin {
			return ErrViewOriginMismatch
		}
		normOrigin = parsed
	}

	sanitized := TSBridgeGrant{
		ViewID:           vid,
		AppID:            binding.AppID,
		Origin:           normOrigin,
		Enabled:          grant.Enabled,
		Revoked:          false,
		AllowedMethods:   make(map[BridgeMethod]bool),
		AllowedOpenApps:  make(map[string]bool),
		AllowedTools:     make(map[string]bool),
		AllowWrite:       grant.AllowWrite,
		AllowedObjects:   make(map[string]bool),
		MaxRequestBytes:  grant.effectiveMaxRequestBytes(),
		MaxResponseBytes: grant.effectiveMaxResponseBytes(),
		Timeout:          grant.effectiveTimeout(),
	}
	for m, allow := range grant.AllowedMethods {
		if !allow {
			continue
		}
		if !IsAllowedBridgeMethod(m) {
			return fmt.Errorf("%w: method %q is not in minimal TS Bridge surface", ErrViewPrivilegedForbidden, m)
		}
		sanitized.AllowedMethods[m] = true
	}
	for appID, allow := range grant.AllowedOpenApps {
		if allow && strings.TrimSpace(appID) != "" {
			sanitized.AllowedOpenApps[strings.TrimSpace(appID)] = true
		}
	}
	workspace := strings.TrimSpace(grant.Workspace)
	var toolList []string
	for toolAddr, allow := range grant.AllowedTools {
		if allow {
			norm := strings.ToLower(strings.TrimSpace(toolAddr))
			if norm != "" {
				sanitized.AllowedTools[norm] = true
				toolList = append(toolList, norm)
			}
		}
	}
	sort.Strings(toolList)
	if h.caps != nil {
		for _, toolAddr := range toolList {
			if toolConn, _, hasSlash := strings.Cut(toolAddr, "/"); hasSlash {
				if connWS, exists := h.caps.ConnectionWorkspace(toolConn); exists {
					connWS = strings.TrimSpace(connWS)
					if connWS != "" {
						if workspace == "" {
							workspace = connWS
						} else if connWS != workspace {
							return fmt.Errorf("%w: allowed tool %q belongs to workspace %q, outside view grant workspace %q", ErrViewActionForbidden, toolAddr, connWS, workspace)
						}
					}
				}
			}
		}
	}
	sanitized.Workspace = workspace
	for obj, allow := range grant.AllowedObjects {
		if allow && strings.TrimSpace(obj) != "" {
			sanitized.AllowedObjects[strings.TrimSpace(obj)] = true
		}
	}

	// Mint a real Core AuthRegistry CallerAppView grant when tools.call is enabled,
	// revoking any prior grant for this viewID so Core auth matches UI grants 1:1.
	var newCoreGrant CoreViewGrant
	var hasNewCoreGrant bool
	if h.coreGrants != nil && sanitized.Enabled && sanitized.AllowedMethods[BridgeMethodToolsCall] && len(toolList) > 0 {
		cg, err := h.coreGrants.IssueViewGrant(vid, sanitized.Workspace, []model.ActionName{model.ActionAppInvoke, model.ActionAppRefresh}, toolList)
		if err != nil {
			return err
		}
		newCoreGrant = cg
		hasNewCoreGrant = true
	}

	var oldToken string
	h.mu.Lock()
	if prev, existed := h.coreViewGrants[vid]; existed {
		oldToken = prev.Token
		delete(h.coreViewGrants, vid)
	}
	if hasNewCoreGrant {
		h.coreViewGrants[vid] = newCoreGrant
	}
	h.grants[vid] = &sanitized
	h.mu.Unlock()

	if h.coreGrants != nil && oldToken != "" {
		h.coreGrants.RevokeViewGrant(oldToken)
	}
	// Re-verify live ViewBinding after storing so a concurrent close/navigation
	// during Core grant minting cannot leave an active grant behind (TOCTOU guard).
	if afterB, stillOK := h.sidebar.BindingForViewID(vid); !stillOK || afterB.Revoked || afterB.Origin != normOrigin {
		h.RevokeViewGrant(vid)
		return ErrViewChannelRevoked
	}
	return nil
}

// RevokeViewGrant immediately revokes all TS Bridge capabilities, Core scoped
// view grant, and disposes any `context.provide` handler for viewID (ts-bridge.md §3.4).
func (h *TSBridgeHost) RevokeViewGrant(viewID string) {
	vid := strings.TrimSpace(viewID)
	var tokenToRevoke string
	var mgr CoreViewGrantManager

	h.mu.Lock()
	if g, ok := h.grants[vid]; ok && g != nil {
		g.Revoked = true
		g.Enabled = false
		g.AllowedMethods = nil
		g.AllowedTools = nil
	}
	if prov, ok := h.contextProviders[vid]; ok && prov != nil {
		prov.disposed = true
		delete(h.contextProviders, vid)
	}
	if cg, ok := h.coreViewGrants[vid]; ok {
		tokenToRevoke = cg.Token
		mgr = h.coreGrants
		delete(h.coreViewGrants, vid)
	}
	h.mu.Unlock()

	if mgr != nil && tokenToRevoke != "" {
		mgr.RevokeViewGrant(tokenToRevoke)
	}
}

// HandleRawMessage parses a raw JSON postMessage payload from an external view,
// enforces request and response byte caps, and returns the JSON-encoded response.
func (h *TSBridgeHost) HandleRawMessage(ctx context.Context, rawJSON []byte) []byte {
	if len(rawJSON) > HardBridgeMaxRequestBytes {
		resp := BridgeResponse{
			ProtocolVersion: TSBridgeProtocolVersion,
			Status:          BridgeStatusPayloadTooLarge,
			Code:            "request_too_large",
			Error:           fmt.Sprintf("bridge message %d bytes exceeds hard limit %d", len(rawJSON), HardBridgeMaxRequestBytes),
			WokeModel:       false,
		}
		out, _ := json.Marshal(resp)
		return out
	}
	var req BridgeRequest
	if err := json.Unmarshal(rawJSON, &req); err != nil {
		resp := BridgeResponse{
			ProtocolVersion: TSBridgeProtocolVersion,
			Status:          BridgeStatusInvalidRequest,
			Code:            "invalid_json",
			Error:           fmt.Sprintf("invalid bridge request JSON: %v", err),
			WokeModel:       false,
		}
		out, _ := json.Marshal(resp)
		return out
	}
	resp := h.HandleRequest(ctx, req)
	out, err := json.Marshal(resp)
	if err != nil {
		fallback, _ := json.Marshal(BridgeResponse{
			ProtocolVersion: TSBridgeProtocolVersion,
			RequestID:       req.RequestID,
			ViewID:          req.ViewID,
			NavEpoch:        req.NavEpoch,
			Status:          BridgeStatusInvalidRequest,
			Code:            "marshal_error",
			Error:           err.Error(),
			WokeModel:       false,
		})
		return fallback
	}
	return out
}

// HandleRequest authenticates, authorizes, and executes one TS Bridge request.
// Guarantees:
// - Zero model wake (WokeModel is always false).
// - Strict (ViewID, NavEpoch, Origin, ChannelToken) verification against live ViewBinding.
// - Explicit version handshake and fail-closed rejection of privileged/out-of-scope calls.
// - No duplicate execution of requests already handled by the standard channel.
func (h *TSBridgeHost) HandleRequest(ctx context.Context, req BridgeRequest) BridgeResponse {
	baseResp := BridgeResponse{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       strings.TrimSpace(req.RequestID),
		ViewID:          strings.TrimSpace(req.ViewID),
		NavEpoch:        req.NavEpoch,
		WokeModel:       false,
	}

	if strings.TrimSpace(req.ProtocolVersion) != TSBridgeProtocolVersion {
		baseResp.Status = BridgeStatusInvalidRequest
		baseResp.Code = "unsupported_protocol_version"
		baseResp.Error = fmt.Sprintf("unsupported TS Bridge protocol version %q (expected %q)", req.ProtocolVersion, TSBridgeProtocolVersion)
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if baseResp.RequestID == "" {
		baseResp.Status = BridgeStatusInvalidRequest
		baseResp.Code = "missing_request_id"
		baseResp.Error = "request_id is required"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	// Unconditionally reject any method outside handshake + the 5 minimal capabilities (V2-07, V2-24).
	if req.Method != BridgeMethodHandshake && !IsAllowedBridgeMethod(req.Method) {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "privileged_method_forbidden"
		baseResp.Error = fmt.Sprintf("method %q is forbidden on the optional TS Bridge", req.Method)
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	if h.sidebar == nil {
		baseResp.Status = BridgeStatusUnavailable
		baseResp.Code = "sidebar_unavailable"
		baseResp.Error = "sidebar host is unavailable"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	// Verify live host ViewBinding: revoked, stale epoch, wrong token, or wrong origin all fail closed.
	binding, bindingExists := h.sidebar.BindingForViewID(baseResp.ViewID)
	if !bindingExists || binding.Revoked {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "channel_revoked"
		baseResp.Error = ErrViewChannelRevoked.Error()
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if req.NavEpoch != binding.NavEpoch {
		baseResp.NavEpoch = binding.NavEpoch
		baseResp.Status = BridgeStatusStaleTarget
		baseResp.Code = "stale_nav_epoch"
		baseResp.Error = fmt.Sprintf("stale nav_epoch %d (current %d); old channel rejected", req.NavEpoch, binding.NavEpoch)
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if !constantTimeTokenEqual(req.ChannelToken, binding.ChannelToken) {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "invalid_channel_token"
		baseResp.Error = "invalid or revoked view channel token"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	normOrigin, validOrigin := NormalizeOrigin(req.Origin)
	if !validOrigin || normOrigin != binding.Origin || binding.Trust == AppTrustSystem || strings.HasPrefix(normOrigin, "dorothy-app://") {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "origin_mismatch"
		baseResp.Error = ErrViewOriginMismatch.Error()
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	// Check per-view optional bridge grant (bridge is opt-in; disabled -> capability_unavailable).
	h.mu.Lock()
	grantPtr, hasGrant := h.grants[baseResp.ViewID]
	var grant TSBridgeGrant
	if hasGrant && grantPtr != nil {
		grant = grantPtr.clone()
	}
	h.mu.Unlock()

	if !hasGrant || !grant.Enabled {
		if hasGrant && grant.Revoked {
			baseResp.Status = BridgeStatusDenied
			baseResp.Code = "bridge_revoked"
			baseResp.Error = "bridge grant for this view has been revoked"
		} else {
			baseResp.Status = BridgeStatusUnavailable
			baseResp.Code = "bridge_not_enabled"
			baseResp.Error = "optional TS Bridge is not enabled for this external view"
		}
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if grant.Revoked {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "bridge_revoked"
		baseResp.Error = "bridge grant for this view has been revoked"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if grant.Origin != "" && grant.Origin != normOrigin {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "grant_origin_mismatch"
		baseResp.Error = ErrViewOriginMismatch.Error()
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
	if len(req.Params) > grant.effectiveMaxRequestBytes() {
		baseResp.Status = BridgeStatusPayloadTooLarge
		baseResp.Code = "payload_too_large"
		baseResp.Error = fmt.Sprintf("request params (%d bytes) exceed limit (%d bytes)", len(req.Params), grant.effectiveMaxRequestBytes())
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	if req.Method == BridgeMethodHandshake {
		info := BridgeHandshakeInfo{
			ProtocolVersion:  TSBridgeProtocolVersion,
			ViewID:           binding.ViewID,
			NavEpoch:         binding.NavEpoch,
			Origin:           binding.Origin,
			GrantedMethods:   grant.grantedMethodList(),
			MaxRequestBytes:  grant.effectiveMaxRequestBytes(),
			MaxResponseBytes: grant.effectiveMaxResponseBytes(),
			TimeoutMS:        grant.effectiveTimeout().Milliseconds(),
		}
		baseResp.Status = BridgeStatusOK
		baseResp.Data = info
		h.recordAudit(req, "", baseResp.Status, "ok", true)
		return baseResp
	}

	if !grant.AllowedMethods[req.Method] {
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "method_not_granted"
		baseResp.Error = fmt.Sprintf("method %q is not granted to view %s", req.Method, binding.ViewID)
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}

	switch req.Method {
	case BridgeMethodUIGetTheme:
		return h.handleGetTheme(req, baseResp, grant)
	case BridgeMethodUIOpenApp:
		return h.handleOpenApp(req, baseResp, grant)
	case BridgeMethodToolsCall:
		return h.handleToolsCall(ctx, req, baseResp, binding, grant)
	case BridgeMethodChatAttach:
		return h.handleChatAttach(req, baseResp, binding, grant)
	case BridgeMethodContextProvide:
		baseResp.Status = BridgeStatusInvalidRequest
		baseResp.Code = "use_register_context_provider"
		baseResp.Error = "context.provide callbacks must be registered via RegisterContextProvider"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	default:
		baseResp.Status = BridgeStatusDenied
		baseResp.Code = "method_forbidden"
		baseResp.Error = "unsupported method"
		h.recordAudit(req, "", baseResp.Status, baseResp.Code, false)
		return baseResp
	}
}

func (h *TSBridgeHost) handleGetTheme(req BridgeRequest, resp BridgeResponse, grant TSBridgeGrant) BridgeResponse {
	var theme BridgeThemeInfo
	if h.themeGetter != nil {
		theme = h.themeGetter()
	} else if h.state != nil {
		h.state.mu.Lock()
		cfg := h.state.config
		h.state.mu.Unlock()
		theme = BridgeThemeInfo{
			Theme:      cfg.Theme,
			Dark:       strings.EqualFold(cfg.Theme, "dark"),
			FontSize:   model.ClampFontSize(cfg.FontSize),
			FontFamily: chatFontLabel(cfg.FontFamily),
		}
	} else {
		theme = BridgeThemeInfo{
			Theme:      "system",
			Dark:       false,
			FontSize:   model.DefaultFontSize,
			FontFamily: "系统默认",
		}
	}
	resp.Status = BridgeStatusOK
	resp.Data = theme
	return h.enforceResponseBudget(req, resp, "", grant)
}

func (h *TSBridgeHost) handleOpenApp(req BridgeRequest, resp BridgeResponse, grant TSBridgeGrant) BridgeResponse {
	var params BridgeOpenAppParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Status = BridgeStatusInvalidRequest
			resp.Code = "invalid_params"
			resp.Error = fmt.Sprintf("invalid ui.openApp params: %v", err)
			h.recordAudit(req, "", resp.Status, resp.Code, false)
			return resp
		}
	}
	target := strings.TrimSpace(params.TargetAppID)
	if target == "" {
		resp.Status = BridgeStatusInvalidRequest
		resp.Code = "missing_target_app"
		resp.Error = "target_app_id is required"
		h.recordAudit(req, "", resp.Status, resp.Code, false)
		return resp
	}
	if !grant.AllowedOpenApps[target] {
		resp.Status = BridgeStatusDenied
		resp.Code = "target_app_forbidden"
		resp.Error = fmt.Sprintf("opening app %q is not granted to view %s", target, resp.ViewID)
		h.recordAudit(req, target, resp.Status, resp.Code, false)
		return resp
	}
	objRef := strings.TrimSpace(params.ObjectRef)
	if len(grant.AllowedObjects) > 0 && objRef != "" && !grant.AllowedObjects[objRef] {
		resp.Status = BridgeStatusDenied
		resp.Code = "object_not_granted"
		resp.Error = fmt.Sprintf("object %q is not granted to view %s", objRef, resp.ViewID)
		h.recordAudit(req, target, resp.Status, resp.Code, false)
		return resp
	}
	var proj ViewSnapshotProjection
	dark := false
	if h.snapshotFn != nil {
		proj, dark = h.snapshotFn()
	}
	snap, err := h.sidebar.OpenApp(target, proj, dark)
	if err != nil {
		resp.Status = BridgeStatusUnavailable
		resp.Code = "open_app_failed"
		resp.Error = err.Error()
		h.recordAudit(req, target, resp.Status, resp.Code, false)
		return resp
	}
	if objRef != "" {
		_ = h.sidebar.SetPanelObject(target, objRef)
	}
	resp.Status = BridgeStatusOK
	resp.Data = map[string]any{
		"opened":               true,
		"app_id":               snap.AppID,
		"view_id":              snap.ViewID,
		"config_write_granted": false, // opening settings never grants config mutation (ts-bridge.md §1)
	}
	return h.enforceResponseBudget(req, resp, target, grant)
}

func (h *TSBridgeHost) handleToolsCall(
	ctx context.Context,
	req BridgeRequest,
	resp BridgeResponse,
	binding ViewBinding,
	grant TSBridgeGrant,
) BridgeResponse {
	var params BridgeToolCallParams
	if len(req.Params) == 0 || json.Unmarshal(req.Params, &params) != nil {
		resp.Status = BridgeStatusInvalidRequest
		resp.Code = "invalid_params"
		resp.Error = "tools.call requires a valid JSON object payload"
		h.recordAudit(req, "", resp.Status, resp.Code, false)
		return resp
	}
	connName := strings.ToLower(strings.TrimSpace(params.Connection))
	opName := strings.ToLower(strings.TrimSpace(params.Operation))
	if connName == "" || opName == "" {
		resp.Status = BridgeStatusInvalidRequest
		resp.Code = "missing_tool_target"
		resp.Error = "connection and operation are required"
		h.recordAudit(req, "", resp.Status, resp.Code, false)
		return resp
	}
	targetAddr := connName + "/" + opName
	if !grant.AllowedTools[targetAddr] {
		resp.Status = BridgeStatusDenied
		resp.Code = "tool_not_granted"
		resp.Error = fmt.Sprintf("tool %s is not granted to view %s", targetAddr, binding.ViewID)
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	// Enforce read vs write separation (V2-24): read permission never implies write.
	isMutating := true
	if h.caps != nil {
		if _, opSpec, _, found := h.caps.OperationSpec(connName, opName); found {
			isMutating = opSpec.Mutating
		}
	}
	if isMutating && !grant.AllowWrite {
		resp.Status = BridgeStatusDenied
		resp.Code = "write_operation_forbidden"
		resp.Error = fmt.Sprintf("mutating operation %s denied: view %s has read-only tool permission", targetAddr, binding.ViewID)
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	objRef := strings.TrimSpace(params.ObjectRef)
	if len(grant.AllowedObjects) > 0 && (objRef == "" || !grant.AllowedObjects[objRef]) {
		resp.Status = BridgeStatusDenied
		resp.Code = "object_not_granted"
		resp.Error = fmt.Sprintf("object %q is not granted to view %s", objRef, binding.ViewID)
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	// Deduplicate against standard channel requests so already-handled requests NEVER execute twice (V2-06, V2-24),
	// strictly verifying connection, operation, and object scope to prevent cross-view/cross-object data leaks.
	stdReqID := strings.TrimSpace(params.StandardRequestID)
	if stdReqID == "" {
		stdReqID = strings.TrimSpace(req.StandardRequestID)
	}
	if stdReqID != "" {
		var existing standardChannelRecord
		var seen bool
		if h.mcpApps != nil {
			existing, seen = h.mcpApps.lookupStandardChannelRecord(stdReqID)
		}
		if !seen {
			h.mu.Lock()
			existing, seen = h.handledRequests[stdReqID]
			h.mu.Unlock()
		}
		if seen {
			if !standardRecordMatchesScope(existing, connName, opName, objRef, grant.AllowedObjects) {
				resp.Status = BridgeStatusDenied
				resp.Code = "standard_request_scope_mismatch"
				resp.Error = fmt.Sprintf("standard_request_id %q does not match granted tool/object scope", stdReqID)
				h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
				return resp
			}
			resp.Status = BridgeStatusDuplicateSkipped
			resp.Code = "already_handled_by_standard_channel"
			resp.Data = existing.Result
			return h.enforceResponseBudget(req, resp, targetAddr, grant)
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, grant.effectiveTimeout())
	defer cancel()

	invReq := model.CapabilityInvokeRequest{
		Connection:       connName,
		Operation:        opName,
		Input:            params.Input,
		ObjectRef:        objRef,
		ExpectedRevision: strings.TrimSpace(params.ExpectedRevision),
		ViewID:           binding.ViewID,
		TimeoutMS:        int(grant.effectiveTimeout().Milliseconds()),
	}
	caller := model.CallerIdentity{
		Kind:           model.CallerAppView,
		ID:             binding.ViewID,
		Workspace:      grant.Workspace,
		AllowedActions: []model.ActionName{model.ActionAppInvoke},
		AllowedObjects: []string{targetAddr},
	}
	h.mu.Lock()
	cg, hasCG := h.coreViewGrants[binding.ViewID]
	hasCoreGrants := h.coreGrants != nil
	h.mu.Unlock()
	if hasCoreGrants {
		if !hasCG || cg.Identity.GrantID == "" {
			resp.Status = BridgeStatusDenied
			resp.Code = "core_grant_revoked"
			resp.Error = "Core view capability grant is not active"
			h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
			return resp
		}
		caller = cg.Identity
	}

	var res model.CapabilityInvokeResult
	var execErr error
	if h.coreInvoker != nil {
		rawParams, mErr := json.Marshal(invReq)
		if mErr != nil {
			execErr = mErr
		} else {
			actResp, aErr := h.coreInvoker(callCtx, caller, model.ActionInvokeRequest{
				Action:   model.ActionAppInvoke,
				TargetID: targetAddr,
				Params:   rawParams,
			})
			if aErr != nil {
				execErr = aErr
			} else if typed, ok := actResp.Data.(model.CapabilityInvokeResult); ok {
				res = typed
			} else {
				raw, _ := json.Marshal(actResp.Data)
				_ = json.Unmarshal(raw, &res)
			}
		}
	} else if h.caps != nil {
		var capErr *capability.Error
		res, capErr = h.caps.Invoke(callCtx, invReq)
		if capErr != nil {
			execErr = capErr
		}
	} else {
		resp.Status = BridgeStatusUnavailable
		baseErr := "capability execution backend is not configured"
		resp.Code = "capability_unavailable"
		resp.Error = baseErr
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	// Re-verify view binding after async tool completion so a late response NEVER
	// leaks into a navigated, reloaded, crashed, or closed view (ts-bridge.md §3.4, V2-07).
	afterBinding, stillPresent := h.sidebar.BindingForViewID(binding.ViewID)
	if !stillPresent || afterBinding.Revoked || afterBinding.NavEpoch != binding.NavEpoch || afterBinding.Origin != binding.Origin {
		resp.Status = BridgeStatusStaleTarget
		resp.Code = "view_changed_during_call"
		resp.Error = "view navigated, refreshed, or closed before tool call completed; response discarded"
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	if execErr != nil {
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			if isMutating {
				resp.Status = BridgeStatusUnknownOutcome
				resp.Code = "write_timeout_unknown"
				resp.Error = "mutating tool call timed out; verify state via readback before retrying"
			} else {
				resp.Status = BridgeStatusTimeout
				resp.Code = "timeout"
				resp.Error = execErr.Error()
			}
		} else {
			resp.Status = BridgeStatusDenied
			resp.Code = "tool_call_rejected"
			resp.Error = execErr.Error()
		}
		h.recordAudit(req, targetAddr, resp.Status, resp.Code, false)
		return resp
	}

	if res.State == model.CapabilityStateUnknown || res.ErrorCode == "timeout" {
		if isMutating {
			resp.Status = BridgeStatusUnknownOutcome
			resp.Code = "write_outcome_unknown"
		} else if res.ErrorCode == "timeout" {
			resp.Status = BridgeStatusTimeout
			resp.Code = "timeout"
		} else {
			resp.Status = BridgeStatusUnknownOutcome
			resp.Code = res.ErrorCode
			if resp.Code == "" {
				resp.Code = "unknown_outcome"
			}
		}
		resp.Error = res.Summary
		resp.Data = res
		return h.enforceResponseBudgetWithAudit(req, resp, targetAddr, grant, false)
	}

	if stdReqID != "" {
		h.mu.Lock()
		h.handledRequests[stdReqID] = standardChannelRecord{
			RequestedObjectRef: objRef,
			Result:             res,
		}
		h.mu.Unlock()
		if h.mcpApps != nil {
			h.mcpApps.RecordStandardChannelResultForObject(stdReqID, objRef, res)
		}
	}
	resp.Status = BridgeStatusOK
	resp.Data = res
	return h.enforceResponseBudget(req, resp, targetAddr, grant)
}

func (h *TSBridgeHost) handleChatAttach(
	req BridgeRequest,
	resp BridgeResponse,
	binding ViewBinding,
	grant TSBridgeGrant,
) BridgeResponse {
	if h.state == nil {
		resp.Status = BridgeStatusUnavailable
		resp.Code = "composer_unavailable"
		resp.Error = "chat composer state is not available"
		h.recordAudit(req, "", resp.Status, resp.Code, false)
		return resp
	}
	var params BridgeChatAttachParams
	if len(req.Params) == 0 || json.Unmarshal(req.Params, &params) != nil {
		resp.Status = BridgeStatusInvalidRequest
		resp.Code = "invalid_params"
		resp.Error = "chat.attach requires a valid JSON object payload"
		h.recordAudit(req, "", resp.Status, resp.Code, false)
		return resp
	}
	objRef := strings.TrimSpace(params.ObjectRef)
	if len(grant.AllowedObjects) > 0 && (objRef == "" || !grant.AllowedObjects[objRef]) {
		resp.Status = BridgeStatusDenied
		resp.Code = "object_not_granted"
		resp.Error = fmt.Sprintf("object %q is not granted to view %s", objRef, binding.ViewID)
		h.recordAudit(req, objRef, resp.Status, resp.Code, false)
		return resp
	}

	staged, err := h.state.AddExternalAttachment(ComposerAttachment{
		ID:           strings.TrimSpace(params.ID),
		Kind:         attachExternal,
		Title:        strings.TrimSpace(params.Title),
		Preview:      strings.TrimSpace(params.Preview),
		Content:      params.Content,
		SourceOrigin: binding.Origin,
		ViewID:       binding.ViewID,
		AppID:        binding.AppID,
		ObjectRef:    objRef,
		AttachedAt:   h.now(),
	})
	if err != nil {
		if errors.Is(err, ErrViewActionForbidden) {
			resp.Status = BridgeStatusDenied
			resp.Code = "attachment_id_conflict"
		} else {
			resp.Status = BridgeStatusInvalidRequest
			resp.Code = "invalid_attachment"
		}
		resp.Error = err.Error()
		h.recordAudit(req, objRef, resp.Status, resp.Code, false)
		return resp
	}

	// Explicitly confirm staged-only semantics: NEVER sends a message or wakes Agent (V2-25).
	resp.Status = BridgeStatusOK
	resp.WokeModel = false
	resp.Data = map[string]any{
		"attachment_id": staged.ID,
		"source_origin": staged.SourceOrigin,
		"title":         staged.Title,
		"preview":       staged.Preview,
		"staged":        true,
		"sent":          false,
	}
	return h.enforceResponseBudget(req, resp, objRef, grant)
}

// RegisterContextProvider binds an optional on-demand `context.provide(handler)`
// callback to a live external view's (ViewID, NavEpoch, Origin, ChannelToken)
// and returns a dispose function (ts-bridge.md §2).
func (h *TSBridgeHost) RegisterContextProvider(
	viewID string,
	navEpoch uint64,
	origin string,
	channelToken string,
	handler ContextProviderFunc,
) (dispose func(), err error) {
	if handler == nil {
		return nil, errors.New("context provider handler is required")
	}
	if h.sidebar == nil {
		return nil, errors.New("sidebar host is unavailable")
	}
	binding, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || binding.Revoked || binding.NavEpoch != navEpoch || !constantTimeTokenEqual(channelToken, binding.ChannelToken) {
		return nil, ErrViewChannelRevoked
	}
	normOrigin, valid := NormalizeOrigin(origin)
	if !valid || normOrigin != binding.Origin {
		return nil, ErrViewOriginMismatch
	}

	h.mu.Lock()
	grant, hasGrant := h.grants[viewID]
	if !hasGrant || grant == nil || !grant.Enabled || grant.Revoked || !grant.AllowedMethods[BridgeMethodContextProvide] {
		h.mu.Unlock()
		return nil, ErrViewActionForbidden
	}
	h.nextProviderSeq++
	pid := fmt.Sprintf("ctxprov-%d", h.nextProviderSeq)
	prov := &registeredContextProvider{
		providerID: pid,
		viewID:     viewID,
		navEpoch:   navEpoch,
		origin:     normOrigin,
		handler:    handler,
	}
	h.contextProviders[viewID] = prov
	h.mu.Unlock()

	return func() {
		h.mu.Lock()
		if cur, exists := h.contextProviders[viewID]; exists && cur == prov {
			cur.disposed = true
			delete(h.contextProviders, viewID)
		}
		h.mu.Unlock()
	}, nil
}

// QueryViewContext invokes a view's registered `context.provide` handler on
// demand, enforcing epoch/origin validation, non-blocking timeout, summary
// anchor bounds, and MaxResponseBytes on all query kinds (ts-bridge.md §2, §3.3).
func (h *TSBridgeHost) QueryViewContext(ctx context.Context, viewID string, req ContextQueryRequest) (ContextQueryResponse, BridgeStatus, error) {
	if h.sidebar == nil {
		return ContextQueryResponse{}, BridgeStatusUnavailable, errors.New("sidebar host is unavailable")
	}
	binding, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || binding.Revoked {
		return ContextQueryResponse{}, BridgeStatusDenied, ErrViewChannelRevoked
	}

	h.mu.Lock()
	prov, hasProv := h.contextProviders[viewID]
	grantPtr, hasGrant := h.grants[viewID]
	var grant TSBridgeGrant
	if hasGrant && grantPtr != nil {
		grant = grantPtr.clone()
	}
	h.mu.Unlock()

	if !hasGrant || grantPtr == nil || !grant.Enabled || grant.Revoked || !grant.AllowedMethods[BridgeMethodContextProvide] {
		return ContextQueryResponse{}, BridgeStatusUnavailable, ErrViewActionForbidden
	}
	if !hasProv || prov == nil || prov.disposed || prov.navEpoch != binding.NavEpoch || prov.origin != binding.Origin {
		return ContextQueryResponse{}, BridgeStatusStaleTarget, ErrViewChannelRevoked
	}
	if reqObj := strings.TrimSpace(req.Object); len(grant.AllowedObjects) > 0 && reqObj != "" && !grant.AllowedObjects[reqObj] {
		return ContextQueryResponse{}, BridgeStatusDenied, fmt.Errorf("%w: object %q not granted to view %s", ErrViewObjectForbidden, reqObj, viewID)
	}
	timeout := grant.effectiveTimeout()
	maxRespBytes := grant.effectiveMaxResponseBytes()

	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type providerResult struct {
		res ContextQueryResponse
		err error
	}
	resCh := make(chan providerResult, 1)
	go func() {
		r, e := prov.handler(qCtx, req)
		resCh <- providerResult{res: r, err: e}
	}()

	var res ContextQueryResponse
	var err error
	select {
	case <-qCtx.Done():
		return ContextQueryResponse{}, BridgeStatusTimeout, qCtx.Err()
	case out := <-resCh:
		res = out.res
		err = out.err
	}
	if err != nil {
		if errors.Is(qCtx.Err(), context.DeadlineExceeded) {
			return ContextQueryResponse{}, BridgeStatusTimeout, err
		}
		return ContextQueryResponse{}, BridgeStatusUnavailable, err
	}

	// Re-verify binding didn't change during callback execution.
	afterBinding, stillOK := h.sidebar.BindingForViewID(viewID)
	if !stillOK || afterBinding.Revoked || afterBinding.NavEpoch != prov.navEpoch || afterBinding.Origin != prov.origin {
		return ContextQueryResponse{}, BridgeStatusStaleTarget, ErrViewChannelRevoked
	}

	// Enforce ts-bridge.md §2: summary must return anchor/metadata, never full selection body.
	if req.Kind == ContextQuerySummary {
		res.Text = ""
		res.Selection = truncateRunes(strings.TrimSpace(res.Selection), maxContextSummaryAnchorRunes)
	}
	// Enforce MaxResponseBytes on all context.provide responses (including ContextQuerySelection).
	if raw, mErr := json.Marshal(res); mErr == nil && len(raw) > maxRespBytes {
		return ContextQueryResponse{}, BridgeStatusPayloadTooLarge, fmt.Errorf("context query response (%d bytes) exceeds limit (%d bytes)", len(raw), maxRespBytes)
	}
	switch strings.ToLower(strings.TrimSpace(res.Status)) {
	case "ok":
		if len(grant.AllowedObjects) > 0 {
			resObj := strings.TrimSpace(res.Object)
			if resObj == "" || !grant.AllowedObjects[resObj] {
				return ContextQueryResponse{}, BridgeStatusDenied, fmt.Errorf("%w: object %q not granted to view %s", ErrViewObjectForbidden, resObj, viewID)
			}
		}
		return res, BridgeStatusOK, nil
	case "stale":
		return res, BridgeStatusStaleTarget, nil
	case "unsupported", "unavailable":
		return res, BridgeStatusUnavailable, nil
	default:
		return res, BridgeStatusInvalidRequest, fmt.Errorf("unexpected context provider status %q", res.Status)
	}
}

// AllowedObjectsForView returns a copy of the view's active TSBridgeGrant
// AllowedObjects allowlist, or nil if no active grant restricts objects.
func (h *TSBridgeHost) AllowedObjectsForView(viewID string) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, ok := h.grants[viewID]
	if !ok || g == nil || !g.Enabled || g.Revoked || len(g.AllowedObjects) == 0 {
		return nil
	}
	out := make(map[string]bool, len(g.AllowedObjects))
	for k, v := range g.AllowedObjects {
		if v {
			out[k] = true
		}
	}
	return out
}

// HasActiveContextProvider reports whether viewID currently has an undisposed
// context provider matching its live navigation epoch.
func (h *TSBridgeHost) HasActiveContextProvider(viewID string) bool {
	if h.sidebar == nil {
		return false
	}
	binding, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || binding.Revoked {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	prov, exists := h.contextProviders[viewID]
	return exists && prov != nil && !prov.disposed && prov.navEpoch == binding.NavEpoch && prov.origin == binding.Origin
}

// GenerateBridgeBootstrapJS produces a minimal, frozen JS shim exposing
// `window.__dorothyBridge` (postMessage protocol) for an explicitly granted
// external view. It NEVER injects ipc.json paths, IPC URLs, owner tokens, or
// unrestricted command channels (V2-07, V2-24).
func GenerateBridgeBootstrapJS(binding ViewBinding, grant TSBridgeGrant) string {
	if binding.Revoked || !grant.Enabled || grant.Revoked {
		return "/* dorothy bridge disabled for this view */"
	}
	methods := grant.grantedMethodList()
	meta := map[string]any{
		"protocolVersion":  TSBridgeProtocolVersion,
		"viewId":           binding.ViewID,
		"navEpoch":         binding.NavEpoch,
		"origin":           binding.Origin,
		"channelToken":     binding.ChannelToken,
		"grantedMethods":   methods,
		"maxRequestBytes":  grant.effectiveMaxRequestBytes(),
		"maxResponseBytes": grant.effectiveMaxResponseBytes(),
		"timeoutMs":        grant.effectiveTimeout().Milliseconds(),
	}
	raw, _ := json.Marshal(meta)
	safe := strings.ReplaceAll(string(raw), "</", `<\/`)
	return fmt.Sprintf(`(function(){
  if (window.__dorothyBridge) return;
  const cfg = Object.freeze(%s);
  const granted = new Set(cfg.grantedMethods || []);
  function post(method, params, requestId, standardRequestId) {
    const req = {
      protocol_version: cfg.protocolVersion,
      request_id: requestId || ("req-" + Date.now() + "-" + Math.random().toString(16).slice(2)),
      view_id: cfg.viewId,
      nav_epoch: cfg.navEpoch,
      origin: cfg.origin,
      channel_token: cfg.channelToken,
      method: method,
      params: params || {}
    };
    if (standardRequestId) req.standard_request_id = standardRequestId;
    window.postMessage({ __dorothy_bridge_req: true, payload: req }, cfg.origin);
    return req.request_id;
  }
  const bridge = {
    protocolVersion: cfg.protocolVersion,
    viewId: cfg.viewId,
    navEpoch: cfg.navEpoch,
    origin: cfg.origin,
    hasCapability: function(name) { return granted.has(name); },
    handshake: function(requestId) { return post("bridge.handshake", {}, requestId); },
    ui: Object.freeze({
      getTheme: function(requestId) { return post("ui.getTheme", {}, requestId); },
      openApp: function(targetAppId, params, requestId) {
        return post("ui.openApp", { target_app_id: targetAppId, params: params || {} }, requestId);
      }
    }),
    tools: Object.freeze({
      call: function(connection, operation, input, opts) {
        opts = opts || {};
        return post("tools.call", {
          connection: connection,
          operation: operation,
          input: input || {},
          object_ref: opts.objectRef || "",
          expected_revision: opts.expectedRevision || "",
          standard_request_id: opts.standardRequestId || ""
        }, opts.requestId, opts.standardRequestId);
      }
    }),
    chat: Object.freeze({
      attach: function(content, requestId) {
        return post("chat.attach", content || {}, requestId);
      }
    })
  };
  Object.defineProperty(window, "__dorothyBridge", {
    value: Object.freeze(bridge),
    writable: false,
    configurable: false,
    enumerable: true
  });
})();`, safe)
}

// AuditLog returns a snapshot copy of recent TS Bridge audit entries.
func (h *TSBridgeHost) AuditLog() []BridgeAuditEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]BridgeAuditEntry, len(h.auditLog))
	copy(out, h.auditLog)
	return out
}

func (h *TSBridgeHost) enforceResponseBudget(req BridgeRequest, resp BridgeResponse, target string, grant TSBridgeGrant) BridgeResponse {
	return h.enforceResponseBudgetWithAudit(req, resp, target, grant, true)
}

func (h *TSBridgeHost) enforceResponseBudgetWithAudit(req BridgeRequest, resp BridgeResponse, target string, grant TSBridgeGrant, allowed bool) BridgeResponse {
	if raw, err := json.Marshal(resp.Data); err == nil && len(raw) > grant.effectiveMaxResponseBytes() {
		resp.Status = BridgeStatusPayloadTooLarge
		resp.Code = "response_too_large"
		resp.Error = fmt.Sprintf("response payload (%d bytes) exceeds limit (%d bytes)", len(raw), grant.effectiveMaxResponseBytes())
		resp.Data = nil
		h.recordAudit(req, target, resp.Status, resp.Code, false)
		return resp
	}
	auditCode := resp.Code
	if auditCode == "" {
		auditCode = "ok"
	}
	h.recordAudit(req, target, resp.Status, auditCode, allowed)
	return resp
}

func (h *TSBridgeHost) recordAudit(req BridgeRequest, target string, status BridgeStatus, code string, allowed bool) {
	entry := BridgeAuditEntry{
		Timestamp: h.now(),
		RequestID: strings.TrimSpace(req.RequestID),
		ViewID:    strings.TrimSpace(req.ViewID),
		NavEpoch:  req.NavEpoch,
		Origin:    strings.TrimSpace(req.Origin),
		Method:    req.Method,
		Target:    target,
		Status:    status,
		Code:      code,
		Allowed:   allowed,
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.auditLog) >= maxBridgeAuditEntries {
		h.auditLog = append(h.auditLog[1:], entry)
	} else {
		h.auditLog = append(h.auditLog, entry)
	}
}
