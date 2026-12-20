package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	nethtml "golang.org/x/net/html"

	"dorothy/internal/capability"
	"dorothy/internal/model"
)

const (
	// MCPAppSandboxCSPMeta enforces host-managed sandboxing for standard MCP Apps
	// `ui://` resources mounted inside an untrusted WebView (apps.md §5, V2-06, V2-07).
	MCPAppSandboxCSPMeta = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; form-action 'none'; base-uri 'none'; frame-ancestors 'none'">`

	maxMCPAppPayloadBytes = 64 * 1024
)

// CapabilityActionInvoker executes a Core-authorized action on behalf of a scoped
// CallerIdentity (e.g. CallerAppView). Production and integration tests wire
// `*core.Engine.ExecuteAction` here so view tool calls pass through P2-03 auth
// and P2-13 capability validation without creating an import cycle.
type CapabilityActionInvoker func(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error)

// CoreViewGrant holds a host-managed Core AuthRegistry scoped grant minted for
// a single mounted view. The Core token NEVER leaves the host process or enters WebView JS.
type CoreViewGrant struct {
	Token    string
	Identity model.CallerIdentity
}

// CoreViewGrantManager abstracts `*core.AuthRegistry`'s IssueViewGrant and
// RevokeScopedToken methods so UI hosts mint real Core grants and revoke them
// atomically on origin change, crash, or close (V2-07, V2-24).
type CoreViewGrantManager interface {
	IssueViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (CoreViewGrant, error)
	RevokeViewGrant(token string)
}

// PresentationMode distinguishes the layered presentation tiers in apps.md §2 (V2-06).
type PresentationMode string

const (
	PresentationHeadless         PresentationMode = "headless"
	PresentationForm             PresentationMode = "form"
	PresentationMCPApp           PresentationMode = "mcp_app"
	PresentationReadOnlyFallback PresentationMode = "readonly_fallback"
	PresentationExternalPage     PresentationMode = "external_page"
)

// AppParameterField describes one declarative input field derived from an
// operation's MCP InputSchema or CLI argument boundaries (apps.md §2, V2-06).
type AppParameterField struct {
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
}

// AppParameterForm is the declarative parameter form generated without any
// proprietary SDK or plugin manifest for standard MCP / CLI operations (V2-06).
type AppParameterForm struct {
	Connection    string              `json:"connection"`
	Operation     string              `json:"operation"`
	Summary       string              `json:"summary,omitempty"`
	Mutating      bool                `json:"mutating"`
	StrictKeys    bool                `json:"strict_keys"`
	Fields        []AppParameterField `json:"fields"`
	UIResourceURI string              `json:"ui_resource_uri,omitempty"`
}

// CanonicalBusinessResult is the normalized business value projection compared
// across headless, parameter-form, standard MCP Apps, and read-only fallback
// views to guarantee value consistency (V2-06).
type CanonicalBusinessResult struct {
	Connection     string                       `json:"connection"`
	Operation      string                       `json:"operation"`
	State          model.CapabilityResultState  `json:"state"`
	Confirmation   model.CapabilityConfirmation `json:"confirmation"`
	ObjectRef      string                       `json:"object_ref,omitempty"`
	TargetRevision string                       `json:"target_revision,omitempty"`
	Summary        string                       `json:"summary"`
	Structured     map[string]any               `json:"structured,omitempty"`
	CheckedAt      time.Time                    `json:"checked_at"`
	WokeModel      bool                         `json:"woke_model"`
}

// ExtractCanonicalBusinessResult extracts the normalized business values from a
// CapabilityInvokeResult for cross-path consistency checks (V2-06).
func ExtractCanonicalBusinessResult(res model.CapabilityInvokeResult) CanonicalBusinessResult {
	var structuredCopy map[string]any
	if len(res.Structured) > 0 {
		raw, err := json.Marshal(res.Structured)
		if err == nil {
			_ = json.Unmarshal(raw, &structuredCopy)
		}
	}
	return CanonicalBusinessResult{
		Connection:     res.Connection,
		Operation:      res.Operation,
		State:          res.State,
		Confirmation:   res.Confirmation,
		ObjectRef:      res.ObjectRef,
		TargetRevision: res.TargetRevision,
		Summary:        res.Summary,
		Structured:     structuredCopy,
		CheckedAt:      res.CheckedAt,
		WokeModel:      res.WokeModel,
	}
}

// HistoryResultCard captures an already-executed operation result stored in
// conversation history. Opening it must NEVER replay mutating writes (V2-06).
type HistoryResultCard struct {
	CardID            string
	Title             string
	StandardRequestID string
	Result            model.CapabilityInvokeResult
	UIResourceURI     string
}

// MCPAppMountOptions configures mounting a standard MCP Apps `ui://` view in the
// shared side container.
type MCPAppMountOptions struct {
	AppID             string
	Title             string
	Connection        string
	Operation         string
	Workspace         string
	ResourceURI       string
	ObjectRef         string
	StandardRequestID string
	InitialInput      map[string]any
	InitialResult     *model.CapabilityInvokeResult
	FromHistory       bool
	ReadOnly          bool
	AllowedTools      []string // explicit "connection/operation" whitelist for MCP App tools/call
	AllowWrite        bool
	GrantedObjects    []string
}

// MCPAppViewRecord tracks a host-mounted MCP App or external page session.
type MCPAppViewRecord struct {
	AppID               string                       `json:"app_id"`
	ViewID              string                       `json:"view_id"`
	Mode                PresentationMode             `json:"mode"`
	Connection          string                       `json:"connection,omitempty"`
	Operation           string                       `json:"operation,omitempty"`
	Workspace           string                       `json:"workspace,omitempty"`
	ReadbackOperation   string                       `json:"readback_operation,omitempty"`
	ResourceURI         string                       `json:"resource_uri,omitempty"`
	ResourceDigest      string                       `json:"resource_digest,omitempty"`
	SandboxOrigin       string                       `json:"sandbox_origin"`
	FromHistory         bool                         `json:"from_history,omitempty"`
	ReadOnly            bool                         `json:"read_only,omitempty"`
	FallbackActive      bool                         `json:"fallback_active,omitempty"`
	FallbackReason      string                       `json:"fallback_reason,omitempty"`
	Trackable           bool                         `json:"trackable"`
	Confirmation        model.CapabilityConfirmation `json:"confirmation"`
	ManualCheckHint     string                       `json:"manual_check_hint,omitempty"`
	KnownEvidence       string                       `json:"known_evidence,omitempty"`
	InitialInput        map[string]any               `json:"initial_input,omitempty"`
	LastResult          *model.CapabilityInvokeResult `json:"last_result,omitempty"`
	CanonicalResult     *CanonicalBusinessResult     `json:"canonical_result,omitempty"`
	LastCheckedAt       time.Time                    `json:"last_checked_at"`
	LastConfirmedAt     *time.Time                   `json:"last_confirmed_at,omitempty"`
	ResourceUpdates     int                          `json:"resource_updates"`
	RefreshCount        int                          `json:"refresh_count"`
	WokeModelCount      int                          `json:"woke_model_count"`
	AllowedTools        map[string]bool              `json:"-"`
	AllowWrite          bool                         `json:"allow_write,omitempty"`
	GrantedObjects      map[string]bool              `json:"-"`
	StandardRequestID   string                       `json:"standard_request_id,omitempty"`
	Closed              bool                         `json:"closed,omitempty"`
}

func (r MCPAppViewRecord) clone() MCPAppViewRecord {
	out := r
	if len(r.InitialInput) > 0 {
		out.InitialInput = cloneAnyMap(r.InitialInput)
	}
	if r.LastResult != nil {
		cp := *r.LastResult
		out.LastResult = &cp
	}
	if r.CanonicalResult != nil {
		cp := *r.CanonicalResult
		out.CanonicalResult = &cp
	}
	if r.LastConfirmedAt != nil {
		t := *r.LastConfirmedAt
		out.LastConfirmedAt = &t
	}
	if len(r.AllowedTools) > 0 {
		out.AllowedTools = make(map[string]bool, len(r.AllowedTools))
		for k, v := range r.AllowedTools {
			out.AllowedTools[k] = v
		}
	}
	if len(r.GrantedObjects) > 0 {
		out.GrantedObjects = make(map[string]bool, len(r.GrantedObjects))
		for k, v := range r.GrantedObjects {
			out.GrantedObjects[k] = v
		}
	}
	return out
}

// ExternalPageOnboardOptions configures onboarding an external Web page into the
// shared side container, optionally bound to an explicit P2-13 capability connection.
type ExternalPageOnboardOptions struct {
	AppID             string
	Title             string
	Subtitle          string
	URL               string
	Origin            string
	Connection        string // optional P2-13 capability connection name
	Workspace         string // optional workspace scope (defaults from ConnectionWorkspace)
	ReadbackOperation string // optional read-only refresh op on Connection
	ObjectRef         string
	ExpectedRevision  string
	ReadOnly          bool
	GrantedObjects    []string
	AllowAttachDraft  bool
}

// MCPAppToolCallRequest represents a standard MCP Apps `tools/call` message sent
// from a mounted MCP App view to the Dorothy host (apps.md §2, §5, V2-06, V2-07).
type MCPAppToolCallRequest struct {
	ViewID            string         `json:"view_id"`
	NavEpoch          uint64         `json:"nav_epoch"`
	Origin            string         `json:"origin"`
	ChannelToken      string         `json:"channel_token"`
	Connection        string         `json:"connection"`
	Operation         string         `json:"operation"`
	Input             map[string]any `json:"input,omitempty"`
	ObjectRef         string         `json:"object_ref,omitempty"`
	ExpectedRevision  string         `json:"expected_revision,omitempty"`
	StandardRequestID string         `json:"standard_request_id,omitempty"`
}

type standardChannelRecord struct {
	RequestedObjectRef string
	Result             model.CapabilityInvokeResult
}

// MCPAppHost coordinates standard MCP Apps (`ui://` resources), parameter forms,
// read-only fallback views, and external page onboarding on top of SidebarManager
// and capability.Manager (P2-17: V2-06, V2-07, V2-19).
type MCPAppHost struct {
	mu               sync.Mutex
	sidebar          *SidebarManager
	caps             *capability.Manager
	coreInvoker      CapabilityActionInvoker
	coreGrants       CoreViewGrantManager
	nowFn            func() time.Time
	viewsByApp       map[string]*MCPAppViewRecord
	viewsByID        map[string]*MCPAppViewRecord
	coreViewGrants   map[string]CoreViewGrant // viewID -> Core AuthRegistry grant
	standardRequests map[string]standardChannelRecord
	appearance       MCPAppHostAppearance
	appearanceSynced bool
	extSessions      map[string]*mcpExtAppSession
	extOutbound      func(viewID string, msg []byte)
	extAuditLog      []MCPExtAppAuditEntry
}

// NewMCPAppHost creates a host controller bridging P2-13 capabilities and P2-14
// side WebView views without introducing any proprietary plugin runtime.
func NewMCPAppHost(sidebar *SidebarManager, caps *capability.Manager, coreInvoker CapabilityActionInvoker) *MCPAppHost {
	h := &MCPAppHost{
		sidebar:          sidebar,
		caps:             caps,
		coreInvoker:      coreInvoker,
		nowFn:            time.Now,
		viewsByApp:       make(map[string]*MCPAppViewRecord),
		viewsByID:        make(map[string]*MCPAppViewRecord),
		coreViewGrants:   make(map[string]CoreViewGrant),
		standardRequests: make(map[string]standardChannelRecord),
		appearance:       defaultMCPAppHostAppearance(),
		extSessions:      make(map[string]*mcpExtAppSession),
	}
	if sidebar != nil {
		sidebar.AddLifecycleListener(func(event, viewID, appID string, epoch uint64) {
			h.onSidebarLifecycle(event, viewID, appID, epoch)
		})
	}
	return h
}

// SetCoreGrantManager wires Core's AuthRegistry grant issuer/revoker so every
// mounted MCP App / external view executes through a real registered CallerAppView
// grant that is revoked atomically on origin change, crash, or close (V2-07).
func (h *MCPAppHost) SetCoreGrantManager(mgr CoreViewGrantManager) {
	h.mu.Lock()
	h.coreGrants = mgr
	h.mu.Unlock()
}

func callerIdentityCovers(id model.CallerIdentity, workspace string, actions []model.ActionName, objects []string) bool {
	if strings.TrimSpace(id.Workspace) != strings.TrimSpace(workspace) {
		return false
	}
	for _, a := range actions {
		if !slices.Contains(id.AllowedActions, a) {
			return false
		}
	}
	for _, o := range objects {
		if !slices.Contains(id.AllowedObjects, o) {
			return false
		}
	}
	return true
}

func mergeActions(existing, requested []model.ActionName) []model.ActionName {
	out := make([]model.ActionName, 0, len(existing)+len(requested))
	for _, a := range existing {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	for _, a := range requested {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

func mergeObjects(existing, requested []string) []string {
	set := make(map[string]bool, len(existing)+len(requested))
	for _, o := range existing {
		if t := strings.TrimSpace(o); t != "" {
			set[t] = true
		}
	}
	for _, o := range requested {
		if t := strings.TrimSpace(o); t != "" {
			set[t] = true
		}
	}
	out := make([]string, 0, len(set))
	for o := range set {
		out = append(out, o)
	}
	sort.Strings(out)
	return out
}

func (h *MCPAppHost) ensureCoreViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (model.CallerIdentity, error) {
	if h.sidebar != nil {
		b, ok := h.sidebar.BindingForViewID(viewID)
		if !ok || b.Revoked {
			h.revokeCoreViewGrant(viewID)
			return model.CallerIdentity{}, ErrViewChannelRevoked
		}
	}
	ws := strings.TrimSpace(workspace)
	h.mu.Lock()
	mgr := h.coreGrants
	existing, hasExisting := h.coreViewGrants[viewID]
	h.mu.Unlock()

	if mgr == nil {
		return model.CallerIdentity{
			Kind:           model.CallerAppView,
			ID:             viewID,
			Workspace:      ws,
			AllowedActions: allowedActions,
			AllowedObjects: allowedObjects,
		}, nil
	}
	if hasExisting && existing.Identity.GrantID != "" && callerIdentityCovers(existing.Identity, ws, allowedActions, allowedObjects) {
		return existing.Identity, nil
	}
	// If an existing narrower grant shares the same workspace, preserve its
	// already-granted actions/objects while expanding to cover the new request.
	mintActions := allowedActions
	mintObjects := allowedObjects
	if hasExisting && existing.Identity.GrantID != "" && strings.TrimSpace(existing.Identity.Workspace) == ws {
		mintActions = mergeActions(existing.Identity.AllowedActions, allowedActions)
		mintObjects = mergeObjects(existing.Identity.AllowedObjects, allowedObjects)
	}
	g, err := mgr.IssueViewGrant(viewID, ws, mintActions, mintObjects)
	if err != nil {
		return model.CallerIdentity{}, err
	}
	var oldToken string
	h.mu.Lock()
	if rec, ok := h.viewsByID[viewID]; ok && rec != nil && rec.Closed {
		h.mu.Unlock()
		mgr.RevokeViewGrant(g.Token)
		return model.CallerIdentity{}, ErrViewChannelRevoked
	}
	if prev, existed := h.coreViewGrants[viewID]; existed && prev.Token != "" && prev.Token != g.Token {
		oldToken = prev.Token
	}
	h.coreViewGrants[viewID] = g
	h.mu.Unlock()

	if oldToken != "" {
		mgr.RevokeViewGrant(oldToken)
	}

	// Post-store TOCTOU guard: if the view closed or changed origin concurrently
	// while IssueViewGrant was running, immediately revoke the minted Core token.
	if h.sidebar != nil {
		afterB, stillOK := h.sidebar.BindingForViewID(viewID)
		if !stillOK || afterB.Revoked {
			h.revokeCoreViewGrant(viewID)
			return model.CallerIdentity{}, ErrViewChannelRevoked
		}
	}
	return g.Identity, nil
}

// standardRecordMatchesScope verifies that a cached StandardRequestID record
// matches the caller's exact (connection, operation, objectRef) and view object
// whitelist before serving it, preventing cross-view/cross-object data leaks (Finding 1).
func standardRecordMatchesScope(
	rec standardChannelRecord,
	connName string,
	opName string,
	objRef string,
	allowedObjects map[string]bool,
) bool {
	if !strings.EqualFold(strings.TrimSpace(rec.Result.Connection), strings.TrimSpace(connName)) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(rec.Result.Operation), strings.TrimSpace(opName)) {
		return false
	}
	reqObj := strings.TrimSpace(objRef)
	origObj := strings.TrimSpace(rec.RequestedObjectRef)
	resObj := strings.TrimSpace(rec.Result.ObjectRef)
	if len(allowedObjects) > 0 {
		matchOrig := origObj != "" && allowedObjects[origObj] && (reqObj == "" || origObj == reqObj)
		matchRes := resObj != "" && allowedObjects[resObj] && (reqObj == "" || resObj == reqObj)
		return matchOrig || matchRes
	}
	if reqObj != "" {
		if origObj != "" && origObj == reqObj {
			return true
		}
		if resObj != "" && resObj == reqObj {
			return true
		}
		if origObj != "" || resObj != "" {
			return false
		}
	}
	return true
}

func (h *MCPAppHost) revokeCoreViewGrant(viewID string) {
	h.mu.Lock()
	mgr := h.coreGrants
	g, ok := h.coreViewGrants[viewID]
	if ok {
		delete(h.coreViewGrants, viewID)
	}
	h.mu.Unlock()
	if ok && mgr != nil && g.Token != "" {
		mgr.RevokeViewGrant(g.Token)
	}
}

func (h *MCPAppHost) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *MCPAppHost) onSidebarLifecycle(event, viewID, appID string, _ uint64) {
	if event == "origin_changed" || event == "crash" || event == "close" {
		h.revokeCoreViewGrant(viewID)
	}
	if event == "close" {
		if h.caps != nil && viewID != "" {
			// Stop view-scoped bounded polling while leaving independent background waits running (V2-19).
			h.caps.CloseView(viewID)
		}
		h.mu.Lock()
		if rec, ok := h.viewsByID[viewID]; ok {
			rec.Closed = true
		}
		if rec, ok := h.viewsByApp[appID]; ok && rec.ViewID == viewID {
			rec.Closed = true
		}
		h.mu.Unlock()
	}
	h.onExtAppLifecycle(event, viewID)
}

// RecordStandardChannelResult records an operation result already completed via
// the standard CLI/form/agent channel so neither MCP Apps mount nor TS Bridge
// duplicates that execution (V2-06, V2-24).
func (h *MCPAppHost) RecordStandardChannelResult(requestID string, res model.CapabilityInvokeResult) {
	h.RecordStandardChannelResultForObject(requestID, res.ObjectRef, res)
}

// RecordStandardChannelResultForObject records an operation result along with
// the caller-requested objectRef (preserved separately in case an MCP tool's
// ObjectRefField rewrites Result.ObjectRef).
func (h *MCPAppHost) RecordStandardChannelResultForObject(requestID, requestedObjectRef string, res model.CapabilityInvokeResult) {
	key := strings.TrimSpace(requestID)
	if key == "" {
		return
	}
	h.mu.Lock()
	h.standardRequests[key] = standardChannelRecord{
		RequestedObjectRef: strings.TrimSpace(requestedObjectRef),
		Result:             res,
	}
	h.mu.Unlock()
}

// LookupStandardChannelResult reports whether requestID was already executed on
// the standard channel and returns its recorded result.
func (h *MCPAppHost) LookupStandardChannelResult(requestID string) (model.CapabilityInvokeResult, bool) {
	rec, ok := h.lookupStandardChannelRecord(requestID)
	return rec.Result, ok
}

func (h *MCPAppHost) lookupStandardChannelRecord(requestID string) (standardChannelRecord, bool) {
	key := strings.TrimSpace(requestID)
	if key == "" {
		return standardChannelRecord{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.standardRequests[key]
	return rec, ok
}

// SelectPresentationMode chooses the default presentation tier according to
// apps.md §2 without requiring any custom SDK:
// 1. Standard MCP App when the operation advertises a valid `ui://` resource and WebView is available.
// 2. Parameter form when the operation exposes explicit inputs/schema.
// 3. Headless structured result otherwise (or read-only fallback when UI is unavailable).
func (h *MCPAppHost) SelectPresentationMode(connName, opName string) PresentationMode {
	if h.caps == nil {
		return PresentationHeadless
	}
	cfg, op, disc, ok := h.caps.OperationSpec(connName, opName)
	if !ok || !cfg.Enabled || op.Revoked || op.Exposure == model.ExposureDisabled {
		return PresentationHeadless
	}
	if cfg.Kind == model.CapabilityKindExternalPage {
		return PresentationExternalPage
	}
	if disc.UIResourceURI != "" {
		if h.sidebar != nil && h.sidebar.Backend() != nil && h.sidebar.Backend().Available() {
			return PresentationMCPApp
		}
		return PresentationReadOnlyFallback
	}
	if len(op.RequiredArgs) > 0 || len(op.AllowedArgs) > 0 || len(disc.RequiredInputKeys) > 0 || len(disc.PropertyKeys) > 0 {
		return PresentationForm
	}
	return PresentationHeadless
}

// BuildParameterForm builds a declarative parameter form directly from P2-13
// operation boundaries and discovered MCP InputSchema (V2-06).
func (h *MCPAppHost) BuildParameterForm(connName, opName string) (AppParameterForm, error) {
	if h.caps == nil {
		return AppParameterForm{}, errors.New("capability manager is not configured")
	}
	_, op, disc, ok := h.caps.OperationSpec(connName, opName)
	if !ok {
		return AppParameterForm{}, fmt.Errorf("operation %s/%s not found", connName, opName)
	}
	reqSet := make(map[string]bool)
	allSet := make(map[string]bool)
	for _, k := range op.RequiredArgs {
		k = strings.TrimSpace(k)
		if k != "" {
			reqSet[k] = true
			allSet[k] = true
		}
	}
	for _, k := range disc.RequiredInputKeys {
		k = strings.TrimSpace(k)
		if k != "" {
			reqSet[k] = true
			allSet[k] = true
		}
	}
	for _, k := range op.AllowedArgs {
		k = strings.TrimSpace(k)
		if k != "" {
			allSet[k] = true
		}
	}
	for _, k := range disc.PropertyKeys {
		k = strings.TrimSpace(k)
		if k != "" {
			allSet[k] = true
		}
	}
	names := make([]string, 0, len(allSet))
	for k := range allSet {
		names = append(names, k)
	}
	sort.Strings(names)
	fields := make([]AppParameterField, 0, len(names))
	for _, name := range names {
		fields = append(fields, AppParameterField{
			Name:     name,
			Required: reqSet[name],
		})
	}
	return AppParameterForm{
		Connection:    strings.ToLower(strings.TrimSpace(connName)),
		Operation:     strings.ToLower(strings.TrimSpace(opName)),
		Summary:       op.Summary,
		Mutating:      op.Mutating,
		StrictKeys:    disc.DisallowExtraInput || len(op.AllowedArgs) > 0,
		Fields:        fields,
		UIResourceURI: disc.UIResourceURI,
	}, nil
}

// SubmitParameterForm validates form inputs against AppParameterForm and invokes
// the managed operation through the single standard channel (V2-06).
// If requestID was already executed on the standard channel, it returns the
// recorded result without re-executing the operation.
func (h *MCPAppHost) SubmitParameterForm(
	ctx context.Context,
	form AppParameterForm,
	values map[string]any,
	objectRef string,
	requestID string,
) (model.CapabilityInvokeResult, bool, error) {
	if existing, ok := h.lookupStandardChannelRecord(requestID); ok {
		if !standardRecordMatchesScope(existing, form.Connection, form.Operation, strings.TrimSpace(objectRef), nil) {
			return model.CapabilityInvokeResult{}, false, fmt.Errorf("%w: standard_request_id %q belongs to a different operation/object", ErrViewObjectForbidden, requestID)
		}
		return existing.Result, true, nil
	}
	allowedSet := make(map[string]bool, len(form.Fields))
	for _, f := range form.Fields {
		allowedSet[f.Name] = true
		if f.Required {
			v, exists := values[f.Name]
			if !exists || v == nil || strings.TrimSpace(fmt.Sprint(v)) == "" {
				return model.CapabilityInvokeResult{}, false, fmt.Errorf("missing required form field %q", f.Name)
			}
		}
	}
	if form.StrictKeys {
		for k := range values {
			if !allowedSet[k] {
				return model.CapabilityInvokeResult{}, false, fmt.Errorf("unexpected form field %q", k)
			}
		}
	}
	res, err := h.invokeCapability(ctx, model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "ui-form",
	}, model.ActionAppInvoke, model.CapabilityInvokeRequest{
		Connection: form.Connection,
		Operation:  form.Operation,
		Input:      values,
		ObjectRef:  strings.TrimSpace(objectRef),
	})
	if err != nil {
		return res, false, err
	}
	if requestID != "" {
		h.RecordStandardChannelResultForObject(requestID, strings.TrimSpace(objectRef), res)
	}
	return res, false, nil
}

// MCPAppSandboxOrigin computes a unique, non-routable RFC-2606 origin bound
// strictly to (connection, resourceURI) so MCP Apps never share origins with
// each other, external websites, or `dorothy-app://` system pages (V2-07).
func MCPAppSandboxOrigin(connName, resourceURI string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(connName)) + "|" + strings.TrimSpace(resourceURI)))
	return fmt.Sprintf("https://mcp-app-%s.dorothy.invalid", hex.EncodeToString(sum[:8]))
}

// SanitizeMCPAppHTML wraps a standard MCP Apps `ui://` HTML payload with host
// CSP enforcement, strips HTML comments, `<base>`, `<meta refresh>`, and server
// CSP overrides, and embeds an immutable read-only initial result payload (no
// IPC tokens or credentials!). Stripping comments and rejecting `<head>` tags
// located after `<body`/`<script`/`<style`/`<textarea`/`<title>` ensures host
// CSP can never be neutralized via comment or script-string injection (Finding 3).
func stripUnsafeMCPAppNodes(parent *nethtml.Node) {
	for c := parent.FirstChild; c != nil; {
		next := c.NextSibling
		if shouldStripMCPAppNode(c) {
			parent.RemoveChild(c)
			c = next
			continue
		}
		stripUnsafeMCPAppNodes(c)
		c = next
	}
}

func shouldStripMCPAppNode(n *nethtml.Node) bool {
	if n == nil {
		return false
	}
	if n.Type == nethtml.CommentNode {
		return true
	}
	if n.Type != nethtml.ElementNode {
		return false
	}
	tag := strings.ToLower(strings.TrimSpace(n.Data))
	if tag == "base" {
		return true
	}
	if tag == "meta" {
		for _, attr := range n.Attr {
			if strings.EqualFold(strings.TrimSpace(attr.Key), "http-equiv") {
				val := strings.ToLower(strings.TrimSpace(attr.Val))
				if val == "content-security-policy" || val == "content-security-policy-report-only" || val == "refresh" {
					return true
				}
			}
		}
	}
	return false
}

func renderOpenTag(n *nethtml.Node, tagName string) string {
	shallow := &nethtml.Node{
		Type: nethtml.ElementNode,
		Data: tagName,
		Attr: n.Attr,
	}
	var buf bytes.Buffer
	if err := nethtml.Render(&buf, shallow); err != nil {
		return "<" + tagName + ">"
	}
	closeTag := "</" + tagName + ">"
	rendered := buf.String()
	if idx := strings.LastIndex(rendered, closeTag); idx >= 0 {
		return rendered[:idx]
	}
	return "<" + tagName + ">"
}

func SanitizeMCPAppHTML(rawHTML string, res model.MCPAppResource, initial *model.CapabilityInvokeResult, dark bool) string {
	themePref := "light"
	if dark {
		themePref = "dark"
	}
	app := BuildMCPAppHostAppearance(themePref, dark, model.DefaultFontSize, "")
	return SanitizeMCPAppHTMLWithContext(rawHTML, res, initial, app)
}

func assembleSanitizedMCPAppDocument(rawHTML string, hostMeta string) string {
	doc, err := nethtml.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return fmt.Sprintf("<!DOCTYPE html><html><head>\n%s\n<meta charset=\"utf-8\"></head><body>%s</body></html>", hostMeta, html.EscapeString(rawHTML))
	}
	stripUnsafeMCPAppNodes(doc)

	var htmlNode, headNode *nethtml.Node
	for c := doc.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == nethtml.ElementNode && strings.EqualFold(c.Data, "html") {
			htmlNode = c
			break
		}
	}
	if htmlNode == nil {
		return fmt.Sprintf("<!DOCTYPE html><html><head>\n%s\n<meta charset=\"utf-8\"></head><body></body></html>", hostMeta)
	}
	for c := htmlNode.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == nethtml.ElementNode && strings.EqualFold(c.Data, "head") {
			headNode = c
			break
		}
	}

	var out bytes.Buffer
	out.WriteString("<!DOCTYPE html>")
	out.WriteString(renderOpenTag(htmlNode, "html"))
	if headNode != nil {
		out.WriteString(renderOpenTag(headNode, "head"))
	} else {
		out.WriteString("<head>")
	}
	out.WriteString("\n")
	out.WriteString(hostMeta)
	out.WriteString("\n")
	if headNode != nil {
		for c := headNode.FirstChild; c != nil; c = c.NextSibling {
			_ = nethtml.Render(&out, c)
		}
	}
	out.WriteString("</head>")
	for c := htmlNode.FirstChild; c != nil; c = c.NextSibling {
		if c == headNode {
			continue
		}
		_ = nethtml.Render(&out, c)
	}
	out.WriteString("</html>")
	return out.String()
}

// RenderReadOnlyFallbackHTML renders a self-contained offline read-only fallback
// HTML card carrying the exact same business values when an MCP App `ui://`
// resource fails to load or cannot be mounted (V2-06, apps.md §2).
func RenderReadOnlyFallbackHTML(title, reason string, res *model.CapabilityInvokeResult, dark bool) string {
	bg, fg, card, muted := "#FAF7F4", "#2B2127", "#FFFFFF", "#5D4E57"
	if dark {
		bg, fg, card, muted = "#161317", "#F1E9ED", "#1F1A20", "#C2B3BC"
	}
	summary := "暂无结果"
	stateLabel := "unknown"
	confirmLabel := string(model.ConfirmationNeedsCheck)
	structuredText := ""
	if res != nil {
		summary = res.Summary
		stateLabel = string(res.State)
		confirmLabel = string(res.Confirmation)
		if len(res.Structured) > 0 {
			if raw, err := json.MarshalIndent(res.Structured, "", "  "); err == nil {
				structuredText = string(raw)
			}
		}
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
%s
<title>%s</title>
<style>body{margin:0;padding:16px;background:%s;color:%s;font:13.5px/1.6 system-ui,sans-serif}.card{background:%s;border:1px solid rgba(128,128,128,.25);border-radius:10px;padding:12px;margin-top:10px}.muted{color:%s;font-size:12px}pre{white-space:pre-wrap;word-break:break-word;font-size:12px}</style>
</head>
<body>
<h1>%s（只读回退结果）</h1>
<p class="muted">交互页不可用：%s · 不重复执行原操作</p>
<div class="card">
  <div><strong>状态：</strong>%s / %s</div>
  <div><strong>结论：</strong>%s</div>
  <pre>%s</pre>
</div>
</body>
</html>`,
		MCPAppSandboxCSPMeta,
		html.EscapeString(title),
		bg, fg, card, muted,
		html.EscapeString(title),
		html.EscapeString(reason),
		html.EscapeString(stateLabel),
		html.EscapeString(confirmLabel),
		html.EscapeString(summary),
		html.EscapeString(structuredText),
	)
}

// MountMCPApp mounts a standard MCP Apps `ui://` resource view inside the shared
// side container with strict origin/CSP sandboxing and automatic read-only
// fallback if the resource fails to load or the WebView backend is unavailable (V2-06, V2-07).
//
// If opts.InitialResult is supplied (already produced via the standard channel),
// MountMCPApp delivers that snapshot directly without re-executing the tool.
func (h *MCPAppHost) MountMCPApp(
	ctx context.Context,
	opts MCPAppMountOptions,
	proj ViewSnapshotProjection,
	dark bool,
) (MCPAppViewRecord, *SideAppSnapshot, error) {
	connName := strings.ToLower(strings.TrimSpace(opts.Connection))
	opName := strings.ToLower(strings.TrimSpace(opts.Operation))
	if connName == "" {
		return MCPAppViewRecord{}, nil, errors.New("mcp app connection is required")
	}
	if h.sidebar == nil {
		return MCPAppViewRecord{}, nil, errors.New("sidebar manager is not configured")
	}

	var cfg model.CapabilityConnectionConfig
	var opSpec model.CapabilityOperationSpec
	var disc model.CapabilityDiscoveredTool
	var hasOp bool
	if h.caps != nil && opName != "" {
		cfg, opSpec, disc, hasOp = h.caps.OperationSpec(connName, opName)
	}
	opDisabledReason := ""
	if hasOp {
		if !cfg.Enabled {
			opDisabledReason = fmt.Sprintf("capability connection %q is disabled", connName)
		} else if opSpec.Revoked || opSpec.Exposure == model.ExposureDisabled {
			opDisabledReason = strings.TrimSpace(opSpec.RevokedReason)
			if opDisabledReason == "" {
				opDisabledReason = fmt.Sprintf("operation %s/%s is revoked or disabled", connName, opName)
			}
		}
	}
	if opDisabledReason != "" && !opts.FromHistory {
		return MCPAppViewRecord{}, nil, fmt.Errorf("%w: %s", ErrViewActionForbidden, opDisabledReason)
	}

	workspace := strings.TrimSpace(opts.Workspace)
	if h.caps != nil && connName != "" {
		if connWS, exists := h.caps.ConnectionWorkspace(connName); exists {
			connWS = strings.TrimSpace(connWS)
			if connWS != "" {
				if workspace == "" {
					workspace = connWS
				} else if connWS != workspace {
					return MCPAppViewRecord{}, nil, fmt.Errorf("%w: connection %q belongs to workspace %q, not %q", ErrViewActionForbidden, connName, connWS, workspace)
				}
			}
		}
	}
	if h.caps != nil {
		for _, t := range opts.AllowedTools {
			norm := strings.ToLower(strings.TrimSpace(t))
			if toolConn, _, hasSlash := strings.Cut(norm, "/"); hasSlash {
				if toolWS, exists := h.caps.ConnectionWorkspace(toolConn); exists {
					toolWS = strings.TrimSpace(toolWS)
					if toolWS != "" {
						if workspace == "" {
							workspace = toolWS
						} else if toolWS != workspace {
							return MCPAppViewRecord{}, nil, fmt.Errorf("%w: allowed tool %q belongs to workspace %q, outside view workspace %q", ErrViewActionForbidden, norm, toolWS, workspace)
						}
					}
				}
			}
		}
	}

	resourceURI := strings.TrimSpace(opts.ResourceURI)
	if resourceURI == "" {
		resourceURI = disc.UIResourceURI
	}
	normURI, uriErr := capability.ValidateMCPAppResourceURI(resourceURI)

	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		if opts.FromHistory {
			appID = fmt.Sprintf("mcp-history:%s:%s:%d", connName, opName, h.now().UnixNano())
		} else {
			appID = fmt.Sprintf("mcp-app:%s:%s", connName, opName)
		}
	}
	if existingBinding, alreadyOpen := h.sidebar.BindingFor(appID); alreadyOpen {
		return MCPAppViewRecord{}, nil, fmt.Errorf("%w: app %q is already open as view %s; close before remounting", ErrViewActionForbidden, appID, existingBinding.ViewID)
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = fmt.Sprintf("MCP App · %s/%s", connName, opName)
	}

	readOnly := opts.ReadOnly || opts.FromHistory
	allowWrite := opts.AllowWrite && !readOnly

	if opts.InitialResult != nil && opts.StandardRequestID != "" {
		h.RecordStandardChannelResultForObject(opts.StandardRequestID, opts.ObjectRef, *opts.InitialResult)
	}

	var fetched model.MCPAppResource
	fallbackActive := false
	fallbackReason := ""
	sandboxOrigin := ""
	if opDisabledReason != "" {
		fallbackActive = true
		fallbackReason = opDisabledReason
		readOnly = true
		allowWrite = false
		sandboxOrigin = MCPAppSandboxOrigin(connName, "fallback/"+appID)
	} else if uriErr != nil {
		fallbackActive = true
		fallbackReason = uriErr.Error()
		sandboxOrigin = MCPAppSandboxOrigin(connName, "fallback/"+appID)
	} else {
		sandboxOrigin = MCPAppSandboxOrigin(connName, normURI)
		if h.caps == nil {
			fallbackActive = true
			fallbackReason = "capability manager unavailable"
		} else {
			res, readErr := h.caps.ReadMCPAppResource(ctx, connName, normURI)
			if readErr != nil {
				fallbackActive = true
				fallbackReason = readErr.Message
			} else {
				fetched = res
			}
		}
	}

	htmlDoc := ""
	mode := PresentationMCPApp
	mountAppearance := h.appearanceForMount(proj, dark)
	if fallbackActive {
		mode = PresentationReadOnlyFallback
		htmlDoc = RenderReadOnlyFallbackHTML(title, fallbackReason, opts.InitialResult, mountAppearance.Dark)
	} else {
		htmlDoc = SanitizeMCPAppHTMLWithContext(fetched.HTML, fetched, opts.InitialResult, mountAppearance)
	}

	allowedActions := map[ViewAction]bool{
		ViewActionAttachDraft:  true,
		ViewActionSelectObject: true,
	}
	grantedObjects := make(map[string]bool)
	for _, o := range opts.GrantedObjects {
		if t := strings.TrimSpace(o); t != "" {
			grantedObjects[t] = true
		}
	}
	if obj := strings.TrimSpace(opts.ObjectRef); obj != "" {
		grantedObjects[obj] = true
	}

	desc := SideAppDescriptor{
		AppID:          appID,
		Title:          title,
		Subtitle:       fmt.Sprintf("标准 MCP App · %s", connName),
		Trust:          AppTrustExternal,
		Origin:         sandboxOrigin,
		ReadOnly:       readOnly,
		AllowedActions: allowedActions,
		GrantedObjects: grantedObjects,
		CustomHTML:     htmlDoc,
	}
	if fallbackActive {
		desc.Subtitle = fmt.Sprintf("MCP App 只读回退 · %s", connName)
		desc.ReadOnly = true
	}

	snap, openErr := h.sidebar.OpenExternalApp(desc, proj, dark)
	if openErr != nil {
		return MCPAppViewRecord{}, nil, openErr
	}

	// If the WebView backend was unavailable/degraded, mark read-only fallback explicitly (V2-06).
	if snap.Status == ViewStatusDegraded && !fallbackActive {
		fallbackActive = true
		fallbackReason = snap.DegradedReason
		mode = PresentationReadOnlyFallback
		readOnly = true
		allowWrite = false
	}

	now := h.now()
	rec := MCPAppViewRecord{
		AppID:             appID,
		ViewID:            snap.ViewID,
		Mode:              mode,
		Connection:        connName,
		Operation:         opName,
		Workspace:         workspace,
		ReadbackOperation: opSpec.ReadbackOperation,
		ResourceURI:       normURI,
		ResourceDigest:    fetched.Digest,
		SandboxOrigin:     sandboxOrigin,
		FromHistory:       opts.FromHistory,
		ReadOnly:          readOnly,
		FallbackActive:    fallbackActive,
		FallbackReason:    fallbackReason,
		Trackable:         true,
		Confirmation:      model.ConfirmationNeedsCheck,
		LastCheckedAt:     now,
		InitialInput:      cloneAnyMap(opts.InitialInput),
		AllowedTools:      make(map[string]bool),
		AllowWrite:        allowWrite,
		GrantedObjects:    grantedObjects,
		StandardRequestID: strings.TrimSpace(opts.StandardRequestID),
	}
	if opts.InitialResult != nil {
		cp := *opts.InitialResult
		canon := ExtractCanonicalBusinessResult(cp)
		rec.LastResult = &cp
		rec.CanonicalResult = &canon
		rec.Confirmation = cp.Confirmation
		rec.KnownEvidence = cp.Summary
		if cp.ConfirmedAt != nil {
			t := *cp.ConfirmedAt
			rec.LastConfirmedAt = &t
		}
		if !cp.CheckedAt.IsZero() {
			rec.LastCheckedAt = cp.CheckedAt
		}
	}
	for _, t := range opts.AllowedTools {
		norm := strings.ToLower(strings.TrimSpace(t))
		if norm != "" {
			rec.AllowedTools[norm] = true
		}
	}

	// Mint the exact least-privilege Core AuthRegistry CallerAppView grant at mount time
	// (never for degraded/revoked views), matching allowed tools + readback op 1:1.
	if snap.Status != ViewStatusDegraded && opDisabledReason == "" {
		var coreActions []model.ActionName
		coreObjSet := make(map[string]bool)
		if !rec.FromHistory && !rec.ReadOnly && len(rec.AllowedTools) > 0 {
			coreActions = append(coreActions, model.ActionAppInvoke, model.ActionAppRefresh)
			for toolAddr := range rec.AllowedTools {
				coreObjSet[toolAddr] = true
			}
		} else {
			coreActions = append(coreActions, model.ActionAppRefresh)
		}
		if rec.ReadbackOperation != "" && rec.Connection != "" {
			coreObjSet[rec.Connection+"/"+rec.ReadbackOperation] = true
		} else if !opSpec.Mutating && rec.Connection != "" && rec.Operation != "" {
			coreObjSet[rec.Connection+"/"+rec.Operation] = true
		}
		coreObjs := make([]string, 0, len(coreObjSet))
		for obj := range coreObjSet {
			coreObjs = append(coreObjs, obj)
		}
		sort.Strings(coreObjs)
		if len(coreObjs) > 0 {
			_, _ = h.ensureCoreViewGrant(snap.ViewID, rec.Workspace, coreActions, coreObjs)
		}
	}

	h.mu.Lock()
	if !h.appearanceSynced && (strings.TrimSpace(proj.Theme) != "" || proj.FontSize > 0 || dark) {
		h.appearance = mountAppearance
	}
	recCopy := rec.clone()
	h.viewsByApp[appID] = &recCopy
	h.viewsByID[snap.ViewID] = &recCopy
	h.mu.Unlock()

	return rec.clone(), snap, nil
}

// OpenHistoryResultCard opens a stored historical result card in read-only mode
// (attempting standard MCP Apps presentation if a `ui://` resource is attached
// and falling back cleanly to read-only text/structured output), strictly
// guaranteeing ZERO replay of the original operation (V2-06, apps.md §3.3).
func (h *MCPAppHost) OpenHistoryResultCard(
	ctx context.Context,
	card HistoryResultCard,
	proj ViewSnapshotProjection,
	dark bool,
) (MCPAppViewRecord, *SideAppSnapshot, error) {
	resCopy := card.Result
	resCopy.WokeModel = false
	if card.StandardRequestID != "" {
		h.RecordStandardChannelResult(card.StandardRequestID, resCopy)
	}
	appID := "mcp-history:" + strings.TrimSpace(card.CardID)
	if strings.TrimSpace(card.CardID) == "" {
		appID = fmt.Sprintf("mcp-history:%s:%s:%d", resCopy.Connection, resCopy.Operation, h.now().UnixNano())
	}
	return h.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:             appID,
		Title:             card.Title,
		Connection:        resCopy.Connection,
		Operation:         resCopy.Operation,
		ResourceURI:       card.UIResourceURI,
		ObjectRef:         resCopy.ObjectRef,
		StandardRequestID: card.StandardRequestID,
		InitialResult:     &resCopy,
		FromHistory:       true,
		ReadOnly:          true,
		AllowWrite:        false,
	}, proj, dark)
}

// HandleMCPAppToolCall validates and routes a standard MCP Apps `tools/call`
// request from a mounted MCP App view through Core's scoped `CallerAppView`
// authorization and P2-13 capability validation (V2-06, V2-07).
func (h *MCPAppHost) HandleMCPAppToolCall(ctx context.Context, req MCPAppToolCallRequest) (model.CapabilityInvokeResult, bool, error) {
	if h.sidebar == nil {
		return model.CapabilityInvokeResult{}, false, errors.New("sidebar manager is not configured")
	}
	if raw, err := json.Marshal(req.Input); err == nil && len(raw) > maxMCPAppPayloadBytes {
		return model.CapabilityInvokeResult{}, false, fmt.Errorf("mcp app tool input exceeds %d byte limit", maxMCPAppPayloadBytes)
	}

	binding, ok := h.sidebar.BindingForViewID(req.ViewID)
	if !ok || binding.Revoked {
		return model.CapabilityInvokeResult{}, false, ErrViewChannelRevoked
	}
	if req.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(req.ChannelToken, binding.ChannelToken) {
		return model.CapabilityInvokeResult{}, false, ErrViewChannelRevoked
	}
	normOrigin, validOrigin := NormalizeOrigin(req.Origin)
	if !validOrigin || normOrigin != binding.Origin {
		return model.CapabilityInvokeResult{}, false, ErrViewOriginMismatch
	}

	h.mu.Lock()
	recPtr, exists := h.viewsByID[req.ViewID]
	var rec MCPAppViewRecord
	if exists && recPtr != nil {
		rec = recPtr.clone()
	}
	h.mu.Unlock()
	if !exists || rec.Closed {
		return model.CapabilityInvokeResult{}, false, ErrViewChannelRevoked
	}

	connName := strings.ToLower(strings.TrimSpace(req.Connection))
	opName := strings.ToLower(strings.TrimSpace(req.Operation))
	if connName == "" {
		connName = rec.Connection
	}
	if connName == "" || opName == "" {
		return model.CapabilityInvokeResult{}, false, errors.New("connection and operation are required")
	}
	targetAddr := connName + "/" + opName
	if !rec.AllowedTools[targetAddr] {
		return model.CapabilityInvokeResult{}, false, fmt.Errorf("%w: tool %s is not granted to view %s", ErrViewActionForbidden, targetAddr, req.ViewID)
	}

	// Check operation mutability against view read-only / allow_write grant.
	isMutating := true
	if h.caps != nil {
		if _, opSpec, _, found := h.caps.OperationSpec(connName, opName); found {
			isMutating = opSpec.Mutating
		}
	}
	if isMutating && (rec.ReadOnly || !rec.AllowWrite) {
		return model.CapabilityInvokeResult{}, false, fmt.Errorf("%w: mutating tool %s denied for read-only view", ErrViewReadOnly, targetAddr)
	}

	objRef := strings.TrimSpace(req.ObjectRef)
	if len(rec.GrantedObjects) > 0 && (objRef == "" || !rec.GrantedObjects[objRef]) {
		return model.CapabilityInvokeResult{}, false, fmt.Errorf("%w: object %q not granted to view", ErrViewObjectForbidden, objRef)
	}

	// Prevent duplicate execution when the standard channel already handled this request (V2-06),
	// strictly validating (connection, operation, object_ref) scope to prevent cross-view leaks.
	if req.StandardRequestID != "" {
		if existing, seen := h.lookupStandardChannelRecord(req.StandardRequestID); seen {
			if !standardRecordMatchesScope(existing, connName, opName, objRef, rec.GrantedObjects) {
				return model.CapabilityInvokeResult{}, false, fmt.Errorf("%w: standard_request_id %q does not match granted tool/object scope", ErrViewObjectForbidden, req.StandardRequestID)
			}
			return existing.Result, true, nil
		}
	}

	allowedActions := []model.ActionName{model.ActionAppInvoke, model.ActionAppRefresh}
	allowedObjects := make([]string, 0, len(rec.AllowedTools)+1)
	for toolAddr := range rec.AllowedTools {
		allowedObjects = append(allowedObjects, toolAddr)
	}
	if rec.ReadbackOperation != "" && rec.Connection != "" {
		allowedObjects = append(allowedObjects, rec.Connection+"/"+rec.ReadbackOperation)
	}
	sort.Strings(allowedObjects)
	caller, gErr := h.ensureCoreViewGrant(req.ViewID, rec.Workspace, allowedActions, allowedObjects)
	if gErr != nil {
		return model.CapabilityInvokeResult{}, false, gErr
	}
	res, err := h.invokeCapability(ctx, caller, model.ActionAppInvoke, model.CapabilityInvokeRequest{
		Connection:       connName,
		Operation:        opName,
		Input:            req.Input,
		ObjectRef:        objRef,
		ExpectedRevision: strings.TrimSpace(req.ExpectedRevision),
		ViewID:           req.ViewID,
	})
	if err != nil {
		return res, false, err
	}

	// Re-verify view binding before returning so stale late responses after
	// navigation/refresh/close never write into a new view (apps.md §5, V2-07).
	afterBinding, stillExists := h.sidebar.BindingForViewID(req.ViewID)
	if !stillExists || afterBinding.Revoked || afterBinding.NavEpoch != req.NavEpoch || afterBinding.Origin != normOrigin {
		return model.CapabilityInvokeResult{}, false, ErrViewChannelRevoked
	}

	if req.StandardRequestID != "" {
		h.RecordStandardChannelResultForObject(req.StandardRequestID, objRef, res)
	}
	h.updateViewResult(req.ViewID, res)
	return res, false, nil
}

// RefreshMCPAppView refreshes a mounted MCP App view's `ui://` resource (if
// updated on the MCP server) and performs read-only state readback without ever
// replaying mutating writes or waking the Agent (V2-06, V2-19).
func (h *MCPAppHost) RefreshMCPAppView(
	ctx context.Context,
	appID string,
	proj ViewSnapshotProjection,
	dark bool,
) (MCPAppViewRecord, *SideAppSnapshot, error) {
	h.mu.Lock()
	recPtr, ok := h.viewsByApp[appID]
	if !ok || recPtr == nil || recPtr.Closed {
		h.mu.Unlock()
		return MCPAppViewRecord{}, nil, ErrViewNotFound
	}
	rec := recPtr.clone()
	h.mu.Unlock()

	// Never re-mint Core grants or perform capability readback for a revoked or
	// origin-drifted view (Finding 2).
	if h.sidebar != nil {
		b, hasB := h.sidebar.BindingForViewID(rec.ViewID)
		if !hasB || b.Revoked || (rec.SandboxOrigin != "" && b.Origin != rec.SandboxOrigin) {
			h.revokeCoreViewGrant(rec.ViewID)
			return rec, nil, ErrViewChannelRevoked
		}
	}

	// Check whether the underlying connection or operation was revoked/disabled
	// before contacting the MCP server or minting Core view grants.
	opRevoked := false
	opRevokedReason := ""
	if h.caps != nil && rec.Connection != "" && rec.Operation != "" {
		if cfg, opSpec, _, found := h.caps.OperationSpec(rec.Connection, rec.Operation); found {
			if !cfg.Enabled {
				opRevoked = true
				opRevokedReason = fmt.Sprintf("capability connection %q is disabled", rec.Connection)
			} else if opSpec.Revoked || opSpec.Exposure == model.ExposureDisabled {
				opRevoked = true
				opRevokedReason = strings.TrimSpace(opSpec.RevokedReason)
				if opRevokedReason == "" {
					opRevokedReason = fmt.Sprintf("operation %s/%s is revoked or disabled", rec.Connection, rec.Operation)
				}
			}
		}
	}

	if opRevoked {
		h.revokeCoreViewGrant(rec.ViewID)
		rec.Confirmation = model.ConfirmationRefreshFailed
		rec.KnownEvidence = opRevokedReason
		rec.FallbackActive = true
		rec.FallbackReason = opRevokedReason
		rec.Mode = PresentationReadOnlyFallback
		rec.ReadOnly = true
		rec.AllowWrite = false
		fallbackHTML := RenderReadOnlyFallbackHTML(appID, opRevokedReason, rec.LastResult, dark)
		_ = h.sidebar.UpdateExternalHTML(appID, fallbackHTML)
	} else {
		// 1. Read-only state readback (NEVER replay mutating write!).
		readOp := rec.ReadbackOperation
		if readOp == "" && h.caps != nil && rec.Connection != "" && rec.Operation != "" {
			if _, opSpec, _, found := h.caps.OperationSpec(rec.Connection, rec.Operation); found && !opSpec.Mutating {
				readOp = rec.Operation
			}
		}
		readbackRevoked := false
		readbackErrMsg := ""
		if readOp != "" && h.caps != nil {
			objRef := ""
			if rec.LastResult != nil {
				objRef = rec.LastResult.ObjectRef
			}
			refCaller, gErr := h.ensureCoreViewGrant(rec.ViewID, rec.Workspace, []model.ActionName{model.ActionAppRefresh}, []string{rec.Connection + "/" + readOp})
			if gErr != nil {
				rec.Confirmation = model.ConfirmationRefreshFailed
				rec.KnownEvidence = gErr.Error()
				readbackErrMsg = gErr.Error()
			} else {
				refRes, err := h.invokeCapability(ctx, refCaller, model.ActionAppRefresh, model.CapabilityInvokeRequest{
					Connection: rec.Connection,
					Operation:  readOp,
					ObjectRef:  objRef,
					ViewID:     rec.ViewID,
				})
				if err != nil {
					rec.Confirmation = model.ConfirmationRefreshFailed
					rec.KnownEvidence = err.Error()
					readbackErrMsg = err.Error()
					var capErr *capability.Error
					if errors.As(err, &capErr) && (capErr.Code == "action_revoked" || capErr.Code == "capability_disabled") {
						readbackRevoked = true
					} else if strings.Contains(err.Error(), "action_revoked") || strings.Contains(err.Error(), "capability_disabled") {
						readbackRevoked = true
					}
				} else {
					refRes.WokeModel = false
					cp := refRes
					canon := ExtractCanonicalBusinessResult(cp)
					rec.LastResult = &cp
					rec.CanonicalResult = &canon
					rec.Confirmation = cp.Confirmation
					rec.KnownEvidence = cp.Summary
					if cp.ConfirmedAt != nil {
						t := *cp.ConfirmedAt
						rec.LastConfirmedAt = &t
					}
					rec.LastCheckedAt = cp.CheckedAt
				}
			}
		}

		// 2. Re-fetch ui:// resource to pick up updates or fall back gracefully if revoked/broken.
		if readbackRevoked {
			h.revokeCoreViewGrant(rec.ViewID)
			rec.FallbackActive = true
			rec.FallbackReason = readbackErrMsg
			rec.Mode = PresentationReadOnlyFallback
			rec.ReadOnly = true
			rec.AllowWrite = false
			fallbackHTML := RenderReadOnlyFallbackHTML(appID, readbackErrMsg, rec.LastResult, dark)
			_ = h.sidebar.UpdateExternalHTML(appID, fallbackHTML)
		} else if rec.ResourceURI != "" && h.caps != nil {
			res, readErr := h.caps.ReadMCPAppResource(ctx, rec.Connection, rec.ResourceURI)
			if readErr != nil {
				rec.FallbackActive = true
				rec.FallbackReason = readErr.Message
				rec.Mode = PresentationReadOnlyFallback
				fallbackHTML := RenderReadOnlyFallbackHTML(appID, readErr.Message, rec.LastResult, dark)
				_ = h.sidebar.UpdateExternalHTML(appID, fallbackHTML)
			} else {
				if res.Digest != rec.ResourceDigest {
					rec.ResourceDigest = res.Digest
					rec.ResourceUpdates++
				}
				rec.FallbackActive = false
				rec.FallbackReason = ""
				rec.Mode = PresentationMCPApp
				sanitized := SanitizeMCPAppHTMLWithContext(res.HTML, res, rec.LastResult, h.appearanceForMount(proj, dark))
				_ = h.sidebar.UpdateExternalHTML(appID, sanitized)
			}
		}
	}

	snap, err := h.sidebar.RefreshApp(appID, proj, dark)
	if err != nil {
		return rec, nil, err
	}
	if snap.Status == ViewStatusDegraded {
		rec.FallbackActive = true
		rec.Mode = PresentationReadOnlyFallback
		if snap.DegradedReason != "" {
			rec.FallbackReason = snap.DegradedReason
		}
		rec.ReadOnly = true
		rec.AllowWrite = false
	}
	rec.RefreshCount++
	rec.LastCheckedAt = h.now()

	h.mu.Lock()
	if cur, exists := h.viewsByApp[appID]; exists && cur != nil && !cur.Closed && cur.ViewID == rec.ViewID {
		*cur = rec.clone()
		h.viewsByID[cur.ViewID] = cur
	}
	h.mu.Unlock()
	return rec.clone(), snap, nil
}

// OnboardExternalPage mounts a third-party/external web page inside the shared
// side container with strict external origin isolation and optional P2-13
// capability binding. Unobservable external pages honestly report
// `cannot_auto_confirm` instead of fabricating real-time confirmation (V2-19, V2-07).
func (h *MCPAppHost) OnboardExternalPage(
	ctx context.Context,
	opts ExternalPageOnboardOptions,
	proj ViewSnapshotProjection,
	dark bool,
) (MCPAppViewRecord, *SideAppSnapshot, error) {
	if h.sidebar == nil {
		return MCPAppViewRecord{}, nil, errors.New("sidebar manager is not configured")
	}
	originSrc := strings.TrimSpace(opts.Origin)
	if originSrc == "" {
		originSrc = strings.TrimSpace(opts.URL)
	}
	normOrigin, ok := NormalizeOrigin(originSrc)
	if !ok || strings.HasPrefix(normOrigin, "dorothy-app://") {
		return MCPAppViewRecord{}, nil, fmt.Errorf("%w: external page requires valid http/https origin, got %q", ErrViewOriginMismatch, originSrc)
	}
	if strings.TrimSpace(opts.URL) != "" {
		urlOrigin, urlOK := NormalizeOrigin(opts.URL)
		if !urlOK || urlOrigin != normOrigin {
			return MCPAppViewRecord{}, nil, fmt.Errorf("%w: URL %q does not match origin %q", ErrViewOriginMismatch, opts.URL, normOrigin)
		}
	}

	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		return MCPAppViewRecord{}, nil, errors.New("external page app_id is required")
	}
	if existingBinding, alreadyOpen := h.sidebar.BindingFor(appID); alreadyOpen {
		return MCPAppViewRecord{}, nil, fmt.Errorf("%w: app %q is already open as view %s; close before onboarding again", ErrViewActionForbidden, appID, existingBinding.ViewID)
	}
	allowedActions := map[ViewAction]bool{
		ViewActionSelectObject: true,
	}
	if opts.AllowAttachDraft {
		allowedActions[ViewActionAttachDraft] = true
	}
	grantedObjects := make(map[string]bool)
	for _, o := range opts.GrantedObjects {
		if t := strings.TrimSpace(o); t != "" {
			grantedObjects[t] = true
		}
	}
	if obj := strings.TrimSpace(opts.ObjectRef); obj != "" {
		grantedObjects[obj] = true
	}

	connName := strings.ToLower(strings.TrimSpace(opts.Connection))
	readbackOp := strings.ToLower(strings.TrimSpace(opts.ReadbackOperation))
	workspace := strings.TrimSpace(opts.Workspace)
	if connName != "" && h.caps != nil {
		if connWS, exists := h.caps.ConnectionWorkspace(connName); exists {
			connWS = strings.TrimSpace(connWS)
			if connWS != "" {
				if workspace == "" {
					workspace = connWS
				} else if connWS != workspace {
					return MCPAppViewRecord{}, nil, fmt.Errorf("%w: connection %q belongs to workspace %q, not %q", ErrViewActionForbidden, connName, connWS, workspace)
				}
			}
		}
	}

	desc := SideAppDescriptor{
		AppID:          appID,
		Title:          strings.TrimSpace(opts.Title),
		Subtitle:       strings.TrimSpace(opts.Subtitle),
		Trust:          AppTrustExternal,
		Origin:         normOrigin,
		InitialURL:     strings.TrimSpace(opts.URL),
		ReadOnly:       opts.ReadOnly,
		AllowedActions: allowedActions,
		GrantedObjects: grantedObjects,
	}

	snap, err := h.sidebar.OpenExternalApp(desc, proj, dark)
	if err != nil {
		return MCPAppViewRecord{}, nil, err
	}

	now := h.now()

	rec := MCPAppViewRecord{
		AppID:             appID,
		ViewID:            snap.ViewID,
		Mode:              PresentationExternalPage,
		Connection:        connName,
		Workspace:         workspace,
		ReadbackOperation: readbackOp,
		SandboxOrigin:     normOrigin,
		ReadOnly:          opts.ReadOnly,
		Trackable:         false,
		Confirmation:      model.ConfirmationCannotAutoConfirm,
		ManualCheckHint:   "外部页面内部操作不可自动确认，请直接查看原服务页面或手动刷新",
		KnownEvidence:     fmt.Sprintf("已打开外部页面 %s（默认零特权）", normOrigin),
		LastCheckedAt:     now,
		GrantedObjects:    grantedObjects,
	}

	if connName != "" && h.caps != nil {
		if cfg, opSpec, _, found := h.caps.OperationSpec(connName, readbackOp); found && cfg.Enabled && !opSpec.Revoked && opSpec.Exposure != model.ExposureDisabled && cfg.Kind != model.CapabilityKindExternalPage && cfg.Readback != model.ReadbackUnobservable && !opSpec.Mutating {
			rec.Trackable = true
			rec.ManualCheckHint = ""
			if refCaller, gErr := h.ensureCoreViewGrant(snap.ViewID, rec.Workspace, []model.ActionName{model.ActionAppRefresh}, []string{connName + "/" + readbackOp}); gErr == nil {
				if refRes, refErr := h.invokeCapability(ctx, refCaller, model.ActionAppRefresh, model.CapabilityInvokeRequest{
					Connection:       connName,
					Operation:        readbackOp,
					ObjectRef:        strings.TrimSpace(opts.ObjectRef),
					ExpectedRevision: strings.TrimSpace(opts.ExpectedRevision),
					ViewID:           snap.ViewID,
				}); refErr == nil {
					refRes.WokeModel = false
					cp := refRes
					canon := ExtractCanonicalBusinessResult(cp)
					rec.LastResult = &cp
					rec.CanonicalResult = &canon
					rec.Confirmation = cp.Confirmation
					rec.KnownEvidence = cp.Summary
					if cp.ConfirmedAt != nil {
						t := *cp.ConfirmedAt
						rec.LastConfirmedAt = &t
					}
					rec.LastCheckedAt = cp.CheckedAt
				}
			}
		} else if health, hErr := h.caps.ProbeConnection(ctx, connName); hErr == nil {
			if health.Kind == model.CapabilityKindExternalPage || health.Readback == model.ReadbackUnobservable {
				rec.Trackable = false
				rec.Confirmation = model.ConfirmationCannotAutoConfirm
				rec.KnownEvidence = fmt.Sprintf("连接 %s 为不可自动观察外部页面（readback=%s）", connName, health.Readback)
			}
		}
	}

	h.mu.Lock()
	recCopy := rec.clone()
	h.viewsByApp[appID] = &recCopy
	h.viewsByID[snap.ViewID] = &recCopy
	h.mu.Unlock()

	return rec.clone(), snap, nil
}

// RefreshExternalPage explicitly refreshes an onboarded external page without
// waking the Agent or starting infinite polling. Unobservable pages remain
// honestly `cannot_auto_confirm` with updated check timestamp; trackable pages
// run read-only readback to converge to the latest confirmed state (V2-19).
func (h *MCPAppHost) RefreshExternalPage(
	ctx context.Context,
	appID string,
	objectRef string,
	expectedRev string,
	proj ViewSnapshotProjection,
	dark bool,
) (MCPAppViewRecord, *SideAppSnapshot, error) {
	h.mu.Lock()
	recPtr, ok := h.viewsByApp[appID]
	if !ok || recPtr == nil || recPtr.Closed {
		h.mu.Unlock()
		return MCPAppViewRecord{}, nil, ErrViewNotFound
	}
	rec := recPtr.clone()
	h.mu.Unlock()

	// Never re-mint Core grants or execute capability readback for a revoked or
	// origin-drifted view (Finding 2).
	if h.sidebar != nil {
		b, hasB := h.sidebar.BindingForViewID(rec.ViewID)
		if !hasB || b.Revoked || (rec.SandboxOrigin != "" && b.Origin != rec.SandboxOrigin) {
			h.revokeCoreViewGrant(rec.ViewID)
			return rec, nil, ErrViewChannelRevoked
		}
	}

	if rec.Trackable && rec.Connection != "" && rec.ReadbackOperation != "" && h.caps != nil {
		refCaller, gErr := h.ensureCoreViewGrant(rec.ViewID, rec.Workspace, []model.ActionName{model.ActionAppRefresh}, []string{rec.Connection + "/" + rec.ReadbackOperation})
		if gErr != nil {
			rec.Confirmation = model.ConfirmationRefreshFailed
			rec.KnownEvidence = gErr.Error()
		} else if refRes, refErr := h.invokeCapability(ctx, refCaller, model.ActionAppRefresh, model.CapabilityInvokeRequest{
			Connection:       rec.Connection,
			Operation:        rec.ReadbackOperation,
			ObjectRef:        strings.TrimSpace(objectRef),
			ExpectedRevision: strings.TrimSpace(expectedRev),
			ViewID:           rec.ViewID,
		}); refErr != nil {
			rec.Confirmation = model.ConfirmationRefreshFailed
			rec.KnownEvidence = refErr.Error()
		} else {
			refRes.WokeModel = false
			cp := refRes
			canon := ExtractCanonicalBusinessResult(cp)
			rec.LastResult = &cp
			rec.CanonicalResult = &canon
			rec.Confirmation = cp.Confirmation
			rec.KnownEvidence = cp.Summary
			if cp.ConfirmedAt != nil {
				t := *cp.ConfirmedAt
				rec.LastConfirmedAt = &t
			}
			rec.LastCheckedAt = cp.CheckedAt
		}
	} else {
		// Unobservable external page: honestly report cannot_auto_confirm, never fabricate confirmation!
		rec.Trackable = false
		rec.Confirmation = model.ConfirmationCannotAutoConfirm
		rec.LastCheckedAt = h.now()
		if rec.ManualCheckHint == "" {
			rec.ManualCheckHint = "无法自动确认外部页面状态，请在原服务页面核对"
		}
	}

	snap, err := h.sidebar.RefreshApp(appID, proj, dark)
	if err != nil {
		return rec, nil, err
	}
	rec.RefreshCount++

	h.mu.Lock()
	if cur, exists := h.viewsByApp[appID]; exists && cur != nil && !cur.Closed && cur.ViewID == rec.ViewID {
		*cur = rec.clone()
		h.viewsByID[cur.ViewID] = cur
	}
	h.mu.Unlock()
	return rec.clone(), snap, nil
}

// HandleExternalEvent forwards an incoming MCP notification, duplicate event,
// or disconnect/reconnect signal through P2-13 readback convergence and updates
// any matching bound views with zero model inference (V2-19).
func (h *MCPAppHost) HandleExternalEvent(ctx context.Context, ev model.CapabilityExternalEvent) ([]model.CapabilityEventOutcome, error) {
	if h.caps == nil {
		return nil, errors.New("capability manager is not configured")
	}
	outcomes, capErr := h.caps.HandleExternalEvent(ctx, ev)
	if capErr != nil {
		return outcomes, capErr
	}
	conn := strings.ToLower(strings.TrimSpace(ev.Connection))
	for _, out := range outcomes {
		if out.Result == nil {
			continue
		}
		evObj := strings.TrimSpace(out.ObjectRef)
		if evObj == "" {
			evObj = strings.TrimSpace(ev.ObjectRef)
		}
		var notifyViews []string
		var notifyRes model.CapabilityInvokeResult
		h.mu.Lock()
		for _, rec := range h.viewsByApp {
			if rec == nil || rec.Closed || rec.Connection != conn {
				continue
			}
			// Prevent cross-object state bleed when multiple views share a connection.
			if len(rec.GrantedObjects) > 0 && evObj != "" && !rec.GrantedObjects[evObj] {
				continue
			}
			cp := *out.Result
			cp.WokeModel = false
			canon := ExtractCanonicalBusinessResult(cp)
			rec.LastResult = &cp
			rec.CanonicalResult = &canon
			rec.Confirmation = cp.Confirmation
			rec.KnownEvidence = cp.Summary
			if cp.ConfirmedAt != nil {
				t := *cp.ConfirmedAt
				rec.LastConfirmedAt = &t
			}
			rec.LastCheckedAt = cp.CheckedAt
			if rec.Mode == PresentationMCPApp && !rec.FallbackActive && rec.ViewID != "" {
				notifyViews = append(notifyViews, rec.ViewID)
				notifyRes = cp
			}
		}
		h.mu.Unlock()
		sort.Strings(notifyViews)
		for _, vid := range notifyViews {
			h.PushExtAppToolResult(vid, notifyRes)
		}
	}
	return outcomes, nil
}

// ViewRecord returns a copy of the tracked MCPAppViewRecord for appID.
func (h *MCPAppHost) ViewRecord(appID string) (MCPAppViewRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.viewsByApp[appID]
	if !ok || rec == nil {
		return MCPAppViewRecord{}, false
	}
	return rec.clone(), true
}

func (h *MCPAppHost) updateViewResult(viewID string, res model.CapabilityInvokeResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.viewsByID[viewID]
	if !ok || rec == nil {
		return
	}
	cp := res
	canon := ExtractCanonicalBusinessResult(cp)
	rec.LastResult = &cp
	rec.CanonicalResult = &canon
	rec.Confirmation = cp.Confirmation
	rec.KnownEvidence = cp.Summary
	if cp.ConfirmedAt != nil {
		t := *cp.ConfirmedAt
		rec.LastConfirmedAt = &t
	}
	rec.LastCheckedAt = cp.CheckedAt
}

func (h *MCPAppHost) invokeCapability(
	ctx context.Context,
	caller model.CallerIdentity,
	action model.ActionName,
	in model.CapabilityInvokeRequest,
) (model.CapabilityInvokeResult, error) {
	if h.coreInvoker != nil {
		rawParams, err := json.Marshal(in)
		if err != nil {
			return model.CapabilityInvokeResult{}, err
		}
		target := strings.ToLower(strings.TrimSpace(in.Connection)) + "/" + strings.ToLower(strings.TrimSpace(in.Operation))
		resp, execErr := h.coreInvoker(ctx, caller, model.ActionInvokeRequest{
			Action:   action,
			TargetID: target,
			Params:   rawParams,
		})
		if execErr != nil {
			return model.CapabilityInvokeResult{}, execErr
		}
		if res, ok := resp.Data.(model.CapabilityInvokeResult); ok {
			return res, nil
		}
		// Handle JSON round-tripped map if adapted over IPC.
		rawData, _ := json.Marshal(resp.Data)
		var decoded model.CapabilityInvokeResult
		if err := json.Unmarshal(rawData, &decoded); err == nil && decoded.Connection != "" {
			return decoded, nil
		}
		return model.CapabilityInvokeResult{}, errors.New("unexpected capability action response payload")
	}
	if h.caps == nil {
		return model.CapabilityInvokeResult{}, errors.New("capability manager is not configured")
	}
	if action == model.ActionAppRefresh {
		res, capErr := h.caps.RefreshOperation(ctx, in)
		if capErr != nil {
			return res, capErr
		}
		return res, nil
	}
	res, capErr := h.caps.Invoke(ctx, in)
	if capErr != nil {
		return res, capErr
	}
	return res, nil
}
