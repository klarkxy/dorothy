// Package capability manages explicitly registered CLI tools, standard MCP
// servers, and unobservable external pages under `doro app <conn> <op>`
// without scanning, hijacking, or modifying ACP harness configurations (D157, P2-13).
package capability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/persona"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultCapabilityTimeout = 15 * time.Second
	maxCapabilityTimeout     = 120 * time.Second
	maxOutputBytes           = 1 << 20 // 1 MiB
	defaultPollMaxAttempts   = 5
	hardPollMaxAttempts      = 20
	defaultPollIntervalMS    = 5000
	defaultPollBackoffFactor = 2.0
	maxPollIntervalMS        = 300000
)

var (
	validAliasRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	validEnvVarRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Error represents a structured domain error with HTTP status and machine code.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
}

// PersistenceHooks allows Core to persist capability connections and wait records in bbolt.
type PersistenceHooks struct {
	SaveConnection   func(model.CapabilityConnectionConfig) error
	DeleteConnection func(string) error
	SaveWait         func(model.CapabilityWaitRecord) error
}

// ManagerOptions configures a capability Manager.
type ManagerOptions struct {
	WrapExternal   func(source, content string) string
	Now            func() time.Time
	Persistence    PersistenceHooks
	OnNotify       func(wait model.CapabilityWaitRecord, result model.CapabilityInvokeResult)
	OnCatalogEvent func(payload model.CapabilityEventPayload)
}

type discoveredToolInfo struct {
	meta               model.CapabilityDiscoveredTool
	requiredKeys       map[string]bool
	propertyKeys       map[string]bool
	disallowExtraInput bool
}

type managedConnection struct {
	cfg                model.CapabilityConnectionConfig
	opMu               sync.Mutex
	mcpClient          *mcp.Client
	mcpSession         *mcp.ClientSession
	managedCmd         *exec.Cmd
	connected          bool
	available          bool
	state              string
	unavailableReason  string
	lastProbedAt       time.Time
	toolCatalogVersion int
	discoveredTools    map[string]discoveredToolInfo
	opIncompatible     map[string]string
	pollState          map[string]*refreshPollTracker
}

type refreshPollTracker struct {
	attempts          int
	currentIntervalMS int
	viewID            string
	stopped           bool
}

// Manager owns the lifecycle, discovery, validation, invocation, and deterministic
// readback state of explicitly registered external capabilities.
type Manager struct {
	wrapExternal   func(source, content string) string
	nowFn          func() time.Time
	persistence    PersistenceHooks
	onNotify       func(model.CapabilityWaitRecord, model.CapabilityInvokeResult)
	onCatalogEvent func(model.CapabilityEventPayload)

	mu                 sync.RWMutex
	connections        map[string]*managedConnection
	waits              map[string]*model.CapabilityWaitRecord
	notifiedKeys       map[string]bool
	seenEventIDs       map[string]time.Time
	inMemoryTransports map[string]func(ctx context.Context) (mcp.Transport, error)
	fileReader         func(path string) ([]byte, time.Time, error)
	closed             bool
	bgWG               sync.WaitGroup

	nextWaitSeq atomic.Uint64
}

// NewManager creates a new capability Manager with safe defaults.
func NewManager(opts ManagerOptions) *Manager {
	wrap := opts.WrapExternal
	if wrap == nil {
		wrap = persona.WrapExternalContent
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Manager{
		wrapExternal:       wrap,
		nowFn:              nowFn,
		persistence:        opts.Persistence,
		onNotify:           opts.OnNotify,
		onCatalogEvent:     opts.OnCatalogEvent,
		connections:        make(map[string]*managedConnection),
		waits:              make(map[string]*model.CapabilityWaitRecord),
		notifiedKeys:       make(map[string]bool),
		seenEventIDs:       make(map[string]time.Time),
		inMemoryTransports: make(map[string]func(ctx context.Context) (mcp.Transport, error)),
		fileReader:         defaultFileReader,
	}
}

// RegisterInMemoryTransport attaches a deterministic in-process MCP transport factory
// for a named connection (used by automated tests per D158).
func (m *Manager) RegisterInMemoryTransport(connName string, factory func(ctx context.Context) (mcp.Transport, error)) {
	key := strings.ToLower(strings.TrimSpace(connName))
	if key == "" {
		return
	}
	m.mu.Lock()
	if factory == nil {
		delete(m.inMemoryTransports, key)
	} else {
		m.inMemoryTransports[key] = factory
	}
	m.mu.Unlock()
}

// SetFileReader injects a custom file reader for deterministic file-watch readback tests.
func (m *Manager) SetFileReader(fn func(path string) ([]byte, time.Time, error)) {
	m.mu.Lock()
	if fn == nil {
		m.fileReader = defaultFileReader
	} else {
		m.fileReader = fn
	}
	m.mu.Unlock()
}

// Restore reloads persisted capability connections and waits on Core startup
// without contacting external services eagerly (V2-02, V2-11).
func (m *Manager) Restore(conns []model.CapabilityConnectionConfig, waits []model.CapabilityWaitRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cfg := range conns {
		norm, err := normalizeAndValidateConnection(cfg)
		if err != nil {
			continue
		}
		mc := newManagedConnection(norm)
		m.connections[norm.Name] = mc
	}
	for _, w := range waits {
		cp := cloneWaitRecord(w)
		m.waits[cp.ID] = &cp
		if seq, ok := parseWaitSeq(cp.ID); ok {
			for {
				cur := m.nextWaitSeq.Load()
				if seq <= cur || m.nextWaitSeq.CompareAndSwap(cur, seq) {
					break
				}
			}
		}
		if cp.NotifiedCount > 0 && cp.NotificationKey != "" {
			m.notifiedKeys[cp.NotificationKey] = true
		}
	}
}

// Close shuts down active local MCP client sessions cleanly while strictly honoring
// ProcessOwnership: managed child processes are terminated, external user services are untouched.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	conns := make([]*managedConnection, 0, len(m.connections))
	for _, mc := range m.connections {
		conns = append(conns, mc)
	}
	m.mu.Unlock()

	var firstErr error
	for _, mc := range conns {
		if _, err := m.closeConnectionSession(mc); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	m.bgWG.Wait()
	return firstErr
}

// RegisterConnection explicitly binds or updates a CLI, standard MCP, or external page connection.
func (m *Manager) RegisterConnection(cfg model.CapabilityConnectionConfig) (model.CapabilityHealth, *Error) {
	norm, valErr := normalizeAndValidateConnection(cfg)
	if valErr != nil {
		return model.CapabilityHealth{}, valErr
	}
	norm.UpdatedAt = m.nowFn().UTC()

	m.mu.Lock()
	prev, existed := m.connections[norm.Name]
	var removedOps map[string]bool
	var oldSessionToClose *managedConnection
	if existed {
		newOpSet := make(map[string]bool, len(norm.Operations))
		for _, op := range norm.Operations {
			newOpSet[op.Name] = true
		}
		removedOps = make(map[string]bool)
		for _, oldOp := range prev.cfg.Operations {
			if !newOpSet[oldOp.Name] {
				removedOps[oldOp.Name] = true
			}
		}
		// If connection transport/command/endpoint changed, close prior session cleanly.
		if connectionEndpointChanged(prev.cfg, norm) {
			oldSessionToClose = prev
			mc := newManagedConnection(norm)
			mc.toolCatalogVersion = prev.toolCatalogVersion + 1
			m.connections[norm.Name] = mc
		} else {
			prev.cfg = norm
			prev.toolCatalogVersion++
			if prev.opIncompatible == nil {
				prev.opIncompatible = make(map[string]string)
			}
			// Re-evaluate existing discovered tool compatibility if MCP tools were already probed.
			if len(prev.discoveredTools) > 0 {
				reconcileMCPCompatibilityLocked(prev)
			}
		}
	} else {
		m.connections[norm.Name] = newManagedConnection(norm)
	}

	var affectedWaits []string
	var waitsToPersist []model.CapabilityWaitRecord
	if len(removedOps) > 0 || !norm.Enabled {
		for _, w := range m.waits {
			if w.Connection != norm.Name || w.Status != "watching" {
				continue
			}
			if !norm.Enabled {
				w.Status = "blocked"
				w.BlockedReason = "connection_disabled"
				w.UpdatedAt = m.nowFn().UTC()
				affectedWaits = append(affectedWaits, w.ID)
				waitsToPersist = append(waitsToPersist, cloneWaitRecord(*w))
			} else if removedOps[w.Operation] {
				w.Status = "blocked"
				w.BlockedReason = "operation_removed"
				w.UpdatedAt = m.nowFn().UTC()
				affectedWaits = append(affectedWaits, w.ID)
				waitsToPersist = append(waitsToPersist, cloneWaitRecord(*w))
			}
		}
	}
	mc := m.connections[norm.Name]
	health := m.buildHealthLocked(mc)
	health.AffectedWaits = affectedWaits
	m.mu.Unlock()

	if oldSessionToClose != nil {
		_, _ = m.closeConnectionSession(oldSessionToClose)
	}
	if m.persistence.SaveConnection != nil {
		if err := m.persistence.SaveConnection(norm); err != nil {
			return model.CapabilityHealth{}, &Error{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
	}
	if m.persistence.SaveWait != nil {
		for _, w := range waitsToPersist {
			_ = m.persistence.SaveWait(w)
		}
	}
	m.emitCatalogEvent(model.CapabilityEventPayload{
		Connection: norm.Name,
		Summary:    fmt.Sprintf("registered %s capability %q", norm.Kind, norm.Name),
		WokeModel:  false,
	})
	return health, nil
}

// DisconnectConnection closes Dorothy's local connection without removing the config.
// For external user services, only the local client session closes; external processes are never killed (V2-05).
func (m *Manager) DisconnectConnection(name string) (model.CapabilityDisconnectReport, *Error) {
	return m.teardownConnection(name, false)
}

// RemoveConnection lists affected waits, closes the connection respecting ProcessOwnership,
// marks active waits blocked, and removes the connection from the managed catalog (V2-05).
func (m *Manager) RemoveConnection(name string) (model.CapabilityDisconnectReport, *Error) {
	return m.teardownConnection(name, true)
}

func (m *Manager) teardownConnection(name string, remove bool) (model.CapabilityDisconnectReport, *Error) {
	key := strings.ToLower(strings.TrimSpace(name))
	m.mu.Lock()
	mc, ok := m.connections[key]
	if !ok {
		m.mu.Unlock()
		return model.CapabilityDisconnectReport{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_not_found",
			Message: fmt.Sprintf("managed capability connection %q is not registered", name),
		}
	}

	ownership := mc.cfg.Ownership
	reason := "connection_disconnected"
	if remove {
		reason = "connection_removed"
	}

	var affectedWaits []string
	var waitsToPersist []model.CapabilityWaitRecord
	for _, w := range m.waits {
		if w.Connection == key && w.Status == "watching" {
			w.Status = "blocked"
			w.BlockedReason = reason
			w.UpdatedAt = m.nowFn().UTC()
			affectedWaits = append(affectedWaits, w.ID)
			waitsToPersist = append(waitsToPersist, cloneWaitRecord(*w))
		}
	}
	sort.Strings(affectedWaits)

	if remove {
		delete(m.connections, key)
	} else {
		mc.connected = false
		mc.state = "disconnected"
		mc.unavailableReason = "disconnected by operator"
	}
	m.mu.Unlock()

	terminated, _ := m.closeConnectionSession(mc)

	if remove && m.persistence.DeleteConnection != nil {
		if err := m.persistence.DeleteConnection(key); err != nil {
			return model.CapabilityDisconnectReport{}, &Error{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
	}
	if m.persistence.SaveWait != nil {
		for _, w := range waitsToPersist {
			_ = m.persistence.SaveWait(w)
		}
	}

	externalUntouched := ownership == model.OwnershipExternal
	msg := fmt.Sprintf("disconnected managed connection %q", key)
	if externalUntouched {
		msg = fmt.Sprintf("closed local client session for external service %q without terminating user process", key)
	}
	if remove {
		msg += " and removed from managed catalog"
	}

	m.emitCatalogEvent(model.CapabilityEventPayload{
		Connection: key,
		Summary:    msg,
		WokeModel:  false,
	})

	return model.CapabilityDisconnectReport{
		Connection:               key,
		Ownership:                ownership,
		Removed:                  remove,
		ProcessTerminated:        terminated,
		ExternalProcessUntouched: externalUntouched,
		AffectedWaits:            affectedWaits,
		Message:                  msg,
	}, nil
}

// RevokeOperation immediately revokes a single `doro app <conn> <op>` entry without
// affecting other operations, other connections, or ACP harness configuration (V2-05, V2-71).
func (m *Manager) RevokeOperation(connName, opName, reason string) (model.CapabilityRevokeReport, *Error) {
	cKey := strings.ToLower(strings.TrimSpace(connName))
	oKey := strings.ToLower(strings.TrimSpace(opName))
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "revoked by operator"
	}

	m.mu.Lock()
	mc, ok := m.connections[cKey]
	if !ok {
		m.mu.Unlock()
		return model.CapabilityRevokeReport{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_not_found",
			Message: fmt.Sprintf("managed capability connection %q is not registered", connName),
		}
	}
	idx := -1
	for i := range mc.cfg.Operations {
		if mc.cfg.Operations[i].Name == oKey {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return model.CapabilityRevokeReport{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "operation_not_found",
			Message: fmt.Sprintf("operation %q is not registered on connection %q", opName, cKey),
		}
	}

	now := m.nowFn().UTC()
	mc.cfg.Operations[idx].Revoked = true
	mc.cfg.Operations[idx].RevokedAt = &now
	mc.cfg.Operations[idx].RevokedReason = reason
	mc.cfg.Operations[idx].Exposure = model.ExposureDisabled
	mc.cfg.UpdatedAt = now
	mc.toolCatalogVersion++

	var affectedWaits []string
	var waitsToPersist []model.CapabilityWaitRecord
	for _, w := range m.waits {
		if w.Connection == cKey && w.Operation == oKey && w.Status == "watching" {
			w.Status = "blocked"
			w.BlockedReason = "operation_revoked: " + reason
			w.UpdatedAt = now
			affectedWaits = append(affectedWaits, w.ID)
			waitsToPersist = append(waitsToPersist, cloneWaitRecord(*w))
		}
	}
	sort.Strings(affectedWaits)
	cfgCopy := cloneConnectionConfig(mc.cfg)
	m.mu.Unlock()

	if m.persistence.SaveConnection != nil {
		if err := m.persistence.SaveConnection(cfgCopy); err != nil {
			return model.CapabilityRevokeReport{}, &Error{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
	}
	if m.persistence.SaveWait != nil {
		for _, w := range waitsToPersist {
			_ = m.persistence.SaveWait(w)
		}
	}

	m.emitCatalogEvent(model.CapabilityEventPayload{
		Connection: cKey,
		Operation:  oKey,
		Summary:    fmt.Sprintf("revoked doro app %s %s (%s)", cKey, oKey, reason),
		WokeModel:  false,
	})

	return model.CapabilityRevokeReport{
		Connection:             cKey,
		Operation:              oKey,
		Revoked:                true,
		Reason:                 reason,
		AffectedWaits:          affectedWaits,
		HarnessConfigUntouched: true,
		Message:                fmt.Sprintf("revoked doro app %s %s; ACP harness configuration and other tools remain untouched", cKey, oKey),
	}, nil
}

// ListCatalog returns registered connections and explicitly exposed operations filtered by caller visibility.
func (m *Manager) ListCatalog(includeRevoked bool, workspaceFilter string, allowedObjects []string) model.CapabilityCatalogResponse {
	return m.listCatalog(includeRevoked, workspaceFilter, allowedObjects, false)
}

// OperationCatalog skips raw discovery, credentials and wait details. Keep
// connection identities so Core can still enforce project-specific scope.
func (m *Manager) OperationCatalog(includeRevoked bool, workspaceFilter string, allowedObjects []string) model.CapabilityCatalogResponse {
	return m.listCatalog(includeRevoked, workspaceFilter, allowedObjects, true)
}

func (m *Manager) listCatalog(includeRevoked bool, workspaceFilter string, allowedObjects []string, operationsOnly bool) model.CapabilityCatalogResponse {
	m.mu.RLock()
	defer m.mu.RUnlock()

	wsFilter := strings.TrimSpace(workspaceFilter)
	names := make([]string, 0, len(m.connections))
	for name := range m.connections {
		names = append(names, name)
	}
	sort.Strings(names)

	conns := make([]model.CapabilityHealth, 0, len(names))
	ops := make([]model.CapabilityOperationStatus, 0)
	for _, name := range names {
		mc := m.connections[name]
		if wsFilter != "" && mc.cfg.Workspace != "" && mc.cfg.Workspace != wsFilter {
			continue
		}
		var h model.CapabilityHealth
		if operationsOnly {
			h.Connection, h.Workspace = mc.cfg.Name, mc.cfg.Workspace
			h.ManagedOperations = managedOperationsLocked(mc)
		} else {
			h = m.buildHealthLocked(mc)
		}
		filteredOps := make([]model.CapabilityOperationStatus, 0, len(h.ManagedOperations))
		for _, op := range h.ManagedOperations {
			if !includeRevoked && (op.Revoked || op.Exposure == model.ExposureDisabled) {
				continue
			}
			if len(allowedObjects) > 0 && !slices.Contains(allowedObjects, op.Address) && !slices.Contains(allowedObjects, op.Connection) {
				continue
			}
			filteredOps = append(filteredOps, op)
			ops = append(ops, op)
		}
		if len(allowedObjects) > 0 && len(filteredOps) == 0 && !slices.Contains(allowedObjects, h.Connection) {
			continue
		}
		h.ManagedOperations = filteredOps
		conns = append(conns, h)
	}

	hint := ""
	if len(conns) == 0 {
		hint = "No managed external capabilities registered. Existing CLI tools, Skills, and ACP harness tools remain directly usable without Dorothy registration."
	}
	return model.CapabilityCatalogResponse{
		Connections: conns,
		Operations:  ops,
		Hint:        hint,
	}
}

// ConnectionWorkspace returns the workspace scope bound to a registered connection (if any).
func (m *Manager) ConnectionWorkspace(connName string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(connName))
	m.mu.RLock()
	defer m.mu.RUnlock()
	mc, ok := m.connections[key]
	if !ok {
		return "", false
	}
	return mc.cfg.Workspace, true
}

// ProbeConnection checks health, binary/endpoint reachability, credential env presence,
// and (for MCP) connects and discovers upstream tool schemas without executing descriptions.
func (m *Manager) ProbeConnection(ctx context.Context, connName string) (model.CapabilityHealth, *Error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key := strings.ToLower(strings.TrimSpace(connName))
	m.mu.RLock()
	mc, ok := m.connections[key]
	if !ok {
		m.mu.RUnlock()
		return model.CapabilityHealth{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_not_found",
			Message: fmt.Sprintf("managed capability connection %q is not registered", connName),
		}
	}
	cfg := cloneConnectionConfig(mc.cfg)
	m.mu.RUnlock()

	switch cfg.Kind {
	case model.CapabilityKindCLI:
		return m.probeCLI(mc, cfg), nil
	case model.CapabilityKindMCP:
		return m.probeMCP(ctx, mc, cfg)
	case model.CapabilityKindExternalPage:
		now := m.nowFn().UTC()
		m.mu.Lock()
		mc.lastProbedAt = now
		mc.available = cfg.Enabled
		mc.connected = false
		mc.state = "unobservable"
		mc.unavailableReason = "external page provides no notification or readback API; state cannot be auto-confirmed"
		h := m.buildHealthLocked(mc)
		m.mu.Unlock()
		return h, nil
	default:
		return model.CapabilityHealth{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_capability_kind",
			Message: fmt.Sprintf("unsupported capability kind %q", cfg.Kind),
		}
	}
}

func (m *Manager) probeCLI(mc *managedConnection, cfg model.CapabilityConnectionConfig) model.CapabilityHealth {
	now := m.nowFn().UTC()
	avail := false
	state := "unavailable"
	reason := ""

	if !cfg.Enabled {
		reason = "connection is disabled"
	} else if _, err := resolveCLIExecutable(cfg.Command); err != nil {
		reason = fmt.Sprintf("command %q not found: %v", cfg.Command, err)
	} else if cfg.WorkDir != "" {
		if st, err := os.Stat(cfg.WorkDir); err != nil || !st.IsDir() {
			reason = fmt.Sprintf("work_dir %q is not accessible", cfg.WorkDir)
		} else {
			avail = true
			state = "ready"
		}
	} else {
		avail = true
		state = "ready"
	}

	m.mu.Lock()
	mc.lastProbedAt = now
	mc.available = avail
	mc.connected = avail
	mc.state = state
	mc.unavailableReason = reason
	h := m.buildHealthLocked(mc)
	m.mu.Unlock()
	return h
}

// Invoke executes an explicitly registered `doro app <connection> <operation>` action.
func (m *Manager) Invoke(ctx context.Context, req model.CapabilityInvokeRequest) (model.CapabilityInvokeResult, *Error) {
	return m.invokeInternal(ctx, req, false)
}

func (m *Manager) invokeInternal(ctx context.Context, req model.CapabilityInvokeRequest, readbackOnly bool) (model.CapabilityInvokeResult, *Error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cKey := strings.ToLower(strings.TrimSpace(req.Connection))
	oKey := strings.ToLower(strings.TrimSpace(req.Operation))

	m.mu.RLock()
	mc, ok := m.connections[cKey]
	if !ok {
		m.mu.RUnlock()
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_unavailable",
			Message: fmt.Sprintf("capability connection %q is not registered; check `doro app list`", req.Connection),
		}
	}
	cfg := cloneConnectionConfig(mc.cfg)
	var op *model.CapabilityOperationSpec
	for i := range cfg.Operations {
		if cfg.Operations[i].Name == oKey {
			opCopy := cfg.Operations[i]
			op = &opCopy
			break
		}
	}
	incompatReason := ""
	if mc.opIncompatible != nil {
		incompatReason = mc.opIncompatible[oKey]
	}
	m.mu.RUnlock()

	if !cfg.Enabled {
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_disabled",
			Message: fmt.Sprintf("capability connection %q is disabled", cKey),
		}
	}
	if op == nil {
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "operation_not_found",
			Message: fmt.Sprintf("operation %q is not exposed on connection %q", req.Operation, cKey),
		}
	}
	if op.Revoked || op.Exposure == model.ExposureDisabled {
		reason := op.RevokedReason
		if reason == "" {
			reason = "operation is disabled or revoked"
		}
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusForbidden,
			Code:    "action_revoked",
			Message: fmt.Sprintf("doro app %s %s has been revoked: %s", cKey, oKey, reason),
		}
	}
	if incompatReason != "" {
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusConflict,
			Code:    "operation_incompatible",
			Message: fmt.Sprintf("doro app %s %s is unavailable after tool update: %s", cKey, oKey, incompatReason),
		}
	}
	if readbackOnly && op.Mutating {
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "refresh_requires_readonly",
			Message: fmt.Sprintf("doro app %s %s is mutating; refresh/readback never replays write operations", cKey, oKey),
		}
	}

	if strings.TrimSpace(req.FilePath) != "" {
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "file_path_not_allowed",
			Message: "server-side file_path is forbidden; read files client-side and pass via stdin or input",
		}
	}

	effectiveInput := req.Input
	if cfg.Kind == model.CapabilityKindMCP && len(effectiveInput) == 0 && strings.TrimSpace(req.Stdin) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(req.Stdin), &parsed); err != nil || parsed == nil {
			errObj := &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_params",
				Message: "MCP stdin payload must be a valid JSON object",
			}
			return model.CapabilityInvokeResult{
				State:        model.CapabilityStateFailed,
				Confirmation: model.ConfirmationRefreshFailed,
				Trackable:    true,
				Source:       fmt.Sprintf("app:%s/%s", cKey, oKey),
				Connection:   cKey,
				Operation:    oKey,
				Kind:         cfg.Kind,
				Account:      cfg.Account,
				ObjectRef:    strings.TrimSpace(req.ObjectRef),
				Summary:      errObj.Message,
				ErrorCode:    errObj.Code,
				Error:        errObj.Message,
				CheckedAt:    m.nowFn().UTC(),
				WokeModel:    false,
			}, errObj
		}
		effectiveInput = parsed
	}

	if err := validateOperationInputBoundary(*op, effectiveInput); err != nil {
		now := m.nowFn().UTC()
		return model.CapabilityInvokeResult{
			State:        model.CapabilityStateFailed,
			Confirmation: model.ConfirmationRefreshFailed,
			Trackable:    cfg.Kind != model.CapabilityKindExternalPage,
			Source:       fmt.Sprintf("app:%s/%s", cKey, oKey),
			Connection:   cKey,
			Operation:    oKey,
			Kind:         cfg.Kind,
			Account:      cfg.Account,
			ObjectRef:    strings.TrimSpace(req.ObjectRef),
			Summary:      err.Message,
			ErrorCode:    err.Code,
			Error:        err.Message,
			CheckedAt:    now,
			WokeModel:    false,
		}, err
	}

	switch cfg.Kind {
	case model.CapabilityKindExternalPage:
		now := m.nowFn().UTC()
		evidence := fmt.Sprintf("external page %s (opened/checked at %s)", cfg.Endpoint, now.Format(time.RFC3339))
		if strings.TrimSpace(req.ObjectRef) != "" {
			evidence = fmt.Sprintf("object %s on external page %s (checked at %s)", req.ObjectRef, cfg.Endpoint, now.Format(time.RFC3339))
		}
		return model.CapabilityInvokeResult{
			State:           model.CapabilityStateUnknown,
			Confirmation:    model.ConfirmationCannotAutoConfirm,
			Trackable:       false,
			Source:          fmt.Sprintf("app:%s/%s", cKey, oKey),
			Connection:      cKey,
			Operation:       oKey,
			Kind:            cfg.Kind,
			Account:         cfg.Account,
			ObjectRef:       strings.TrimSpace(req.ObjectRef),
			Summary:         "External page is unobservable; state cannot be automatically confirmed.",
			KnownEvidence:   evidence,
			ManualCheckHint: fmt.Sprintf("Verify status directly in the original service: %s", cfg.Endpoint),
			DelayedNotice:   "External page clicks or closures are not observable by Dorothy.",
			CheckedAt:       now,
			WokeModel:       false,
		}, nil

	case model.CapabilityKindCLI:
		res := m.invokeCLI(ctx, cfg, *op, req)
		if !readbackOnly && op.Mutating && op.ReadbackOperation != "" && (res.State == model.CapabilityStateOK || res.State == model.CapabilityStateAccepted) {
			res = m.performPostWriteReadback(ctx, cfg, *op, req, res)
		}
		return res, nil

	case model.CapabilityKindMCP:
		res := m.invokeMCP(ctx, mc, cfg, *op, req)
		if !readbackOnly && op.Mutating && op.ReadbackOperation != "" && (res.State == model.CapabilityStateOK || res.State == model.CapabilityStateAccepted) {
			res = m.performPostWriteReadback(ctx, cfg, *op, req, res)
		}
		return res, nil

	default:
		return model.CapabilityInvokeResult{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_capability_kind",
			Message: fmt.Sprintf("unsupported capability kind %q", cfg.Kind),
		}
	}
}

func (m *Manager) performPostWriteReadback(
	ctx context.Context,
	cfg model.CapabilityConnectionConfig,
	writeOp model.CapabilityOperationSpec,
	origReq model.CapabilityInvokeRequest,
	writeRes model.CapabilityInvokeResult,
) model.CapabilityInvokeResult {
	rbReq := model.CapabilityInvokeRequest{
		Connection:       cfg.Name,
		Operation:        writeOp.ReadbackOperation,
		ObjectRef:        firstNonEmpty(writeRes.ObjectRef, origReq.ObjectRef),
		ExpectedRevision: firstNonEmpty(writeRes.TargetRevision, origReq.ExpectedRevision),
		TimeoutMS:        origReq.TimeoutMS,
	}
	// Populate readback input respecting the readback operation's AllowedArgs boundary.
	var rbOp *model.CapabilityOperationSpec
	for i := range cfg.Operations {
		if cfg.Operations[i].Name == writeOp.ReadbackOperation {
			opCopy := cfg.Operations[i]
			rbOp = &opCopy
			break
		}
	}
	rbInput := make(map[string]any)
	if rbOp != nil {
		for k, v := range origReq.Input {
			if len(rbOp.AllowedArgs) == 0 || slices.Contains(rbOp.AllowedArgs, k) {
				rbInput[k] = v
			}
		}
		if rbReq.ObjectRef != "" && (len(rbOp.AllowedArgs) == 0 || slices.Contains(rbOp.AllowedArgs, "object_ref")) {
			if _, exists := rbInput["object_ref"]; !exists {
				rbInput["object_ref"] = rbReq.ObjectRef
			}
		}
	}
	if len(rbInput) > 0 {
		rbReq.Input = rbInput
	}
	rbRes, rbErr := m.invokeInternal(ctx, rbReq, true)
	if rbErr != nil {
		writeRes.ReadbackPerformed = true
		writeRes.ReadbackOperation = writeOp.ReadbackOperation
		writeRes.State = model.CapabilityStateUnknown
		writeRes.Confirmation = model.ConfirmationNeedsCheck
		writeRes.Summary = fmt.Sprintf("write completed (%s) but readback %s failed: %s", writeOp.Name, writeOp.ReadbackOperation, rbErr.Message)
		writeRes.ErrorCode = "readback_failed"
		writeRes.Error = rbErr.Message
		writeRes.WokeModel = false
		return writeRes
	}
	rbRes.ReadbackPerformed = true
	rbRes.ReadbackOperation = writeOp.ReadbackOperation
	rbRes.Source = writeRes.Source
	rbRes.Operation = writeOp.Name
	rbRes.WokeModel = false
	if rbRes.State == model.CapabilityStateOK {
		rbRes.Summary = fmt.Sprintf("write %s verified via readback %s: %s", writeOp.Name, writeOp.ReadbackOperation, rbRes.Summary)
	}
	return rbRes
}

func managedOperationsLocked(mc *managedConnection) []model.CapabilityOperationStatus {
	cfg := mc.cfg
	trackable := cfg.Kind != model.CapabilityKindExternalPage && cfg.Readback != model.ReadbackUnobservable
	ops := make([]model.CapabilityOperationStatus, 0, len(cfg.Operations))
	for _, op := range cfg.Operations {
		incompat := ""
		if mc.opIncompatible != nil {
			incompat = mc.opIncompatible[op.Name]
		}
		avail := cfg.Enabled && !op.Revoked && op.Exposure != model.ExposureDisabled && incompat == ""
		if (cfg.Kind == model.CapabilityKindCLI || cfg.Kind == model.CapabilityKindMCP) && !mc.lastProbedAt.IsZero() && !mc.available {
			avail = false
		}
		uiURI := ""
		toolName := strings.TrimSpace(op.ToolName)
		if toolName == "" {
			toolName = op.Name
		}
		if info, hasTool := mc.discoveredTools[toolName]; hasTool {
			uiURI = info.meta.UIResourceURI
		}
		ops = append(ops, model.CapabilityOperationStatus{
			Connection:         cfg.Name,
			Operation:          op.Name,
			Address:            cfg.Name + "/" + op.Name,
			CLIUsage:           fmt.Sprintf("doro app %s %s", cfg.Name, op.Name),
			ToolName:           op.ToolName,
			Summary:            op.Summary,
			Exposure:           op.Exposure,
			Mutating:           op.Mutating,
			Trackable:          trackable,
			Available:          avail,
			Revoked:            op.Revoked,
			RevokedReason:      op.RevokedReason,
			IncompatibleReason: incompat,
			ReadbackOperation:  op.ReadbackOperation,
			UIResourceURI:      uiURI,
			RequiredArgs:       slices.Clone(op.RequiredArgs),
			AllowedArgs:        slices.Clone(op.AllowedArgs),
		})
	}

	return ops
}

func (m *Manager) buildHealthLocked(mc *managedConnection) model.CapabilityHealth {
	cfg := mc.cfg
	creds := make([]model.CapabilityCredentialStatus, 0, len(cfg.CredentialRefs))
	for _, ref := range cfg.CredentialRefs {
		_, present := os.LookupEnv(ref.EnvVar)
		creds = append(creds, model.CapabilityCredentialStatus{
			EnvVar:  ref.EnvVar,
			Account: ref.Account,
			Present: present,
		})
	}

	discovered := make([]model.CapabilityDiscoveredTool, 0, len(mc.discoveredTools))
	for _, info := range mc.discoveredTools {
		discovered = append(discovered, info.meta)
	}
	sort.Slice(discovered, func(i, j int) bool {
		return discovered[i].Name < discovered[j].Name
	})

	trackable := cfg.Kind != model.CapabilityKindExternalPage && cfg.Readback != model.ReadbackUnobservable
	ops := managedOperationsLocked(mc)
	var waits []string
	for _, w := range m.waits {
		if w.Connection == cfg.Name && w.Status == "watching" {
			waits = append(waits, w.ID)
		}
	}
	sort.Strings(waits)

	state := mc.state
	if state == "" {
		if !cfg.Enabled {
			state = "disabled"
		} else if cfg.Kind == model.CapabilityKindExternalPage {
			state = "unobservable"
		} else {
			state = "registered"
		}
	}

	return model.CapabilityHealth{
		Connection:         cfg.Name,
		Kind:               cfg.Kind,
		Ownership:          cfg.Ownership,
		Account:            cfg.Account,
		Workspace:          cfg.Workspace,
		Endpoint:           cfg.Endpoint,
		Readback:           cfg.Readback,
		Trackable:          trackable,
		Enabled:            cfg.Enabled,
		Available:          mc.available || (mc.lastProbedAt.IsZero() && cfg.Enabled),
		Connected:          mc.connected,
		State:              state,
		UnavailableReason:  mc.unavailableReason,
		Credentials:        creds,
		DiscoveredTools:    discovered,
		ManagedOperations:  ops,
		AffectedWaits:      waits,
		ToolCatalogVersion: mc.toolCatalogVersion,
		LastProbedAt:       mc.lastProbedAt,
	}
}

func (m *Manager) emitCatalogEvent(payload model.CapabilityEventPayload) {
	if m.onCatalogEvent != nil {
		m.onCatalogEvent(payload)
	}
}

func newManagedConnection(cfg model.CapabilityConnectionConfig) *managedConnection {
	state := "registered"
	if !cfg.Enabled {
		state = "disabled"
	} else if cfg.Kind == model.CapabilityKindExternalPage {
		state = "unobservable"
	}
	return &managedConnection{
		cfg:                cfg,
		state:              state,
		toolCatalogVersion: 1,
		discoveredTools:    make(map[string]discoveredToolInfo),
		opIncompatible:     make(map[string]string),
		pollState:          make(map[string]*refreshPollTracker),
	}
}

func normalizeAndValidateConnection(in model.CapabilityConnectionConfig) (model.CapabilityConnectionConfig, *Error) {
	cfg := cloneConnectionConfig(in)
	cfg.Name = strings.ToLower(strings.TrimSpace(cfg.Name))
	if cfg.Name == "" {
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "capability connection name is required",
		}
	}
	if model.IsReservedCapabilityName(cfg.Name) {
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusConflict,
			Code:    "name_conflict",
			Message: fmt.Sprintf("connection name %q conflicts with a reserved doro core command or doro app verb; choose an explicit alias", cfg.Name),
		}
	}
	if !validAliasRe.MatchString(cfg.Name) {
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_name",
			Message: fmt.Sprintf("connection name %q must match [a-z0-9][a-z0-9_-]{0,47}", cfg.Name),
		}
	}

	cfg.Kind = model.CapabilityKind(strings.ToLower(strings.TrimSpace(string(cfg.Kind))))
	switch cfg.Kind {
	case model.CapabilityKindCLI, model.CapabilityKindMCP, model.CapabilityKindExternalPage:
	default:
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_capability_kind",
			Message: fmt.Sprintf("capability kind must be cli, mcp, or external_page; got %q", cfg.Kind),
		}
	}

	cfg.Account = strings.TrimSpace(cfg.Account)
	cfg.Workspace = strings.TrimSpace(cfg.Workspace)
	cfg.WorkDir = strings.TrimSpace(cfg.WorkDir)
	cfg.Command = strings.TrimSpace(cfg.Command)
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	cfg.Transport = strings.ToLower(strings.TrimSpace(cfg.Transport))

	if strings.ContainsAny(cfg.Command, "\x00\r\n") {
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_command",
			Message: "command must not contain NUL or newline characters",
		}
	}
	for _, a := range cfg.BaseArgs {
		if strings.ContainsAny(a, "\x00") {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_args",
				Message: "base_args must not contain NUL bytes",
			}
		}
	}

	switch cfg.Kind {
	case model.CapabilityKindCLI:
		if cfg.Command == "" {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_command",
				Message: "cli capability requires command",
			}
		}
		if cfg.Ownership == "" {
			cfg.Ownership = model.OwnershipManaged
		}
		if cfg.Ownership == model.OwnershipExternal {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_ownership",
				Message: "cli capabilities spawn local child processes and must use ownership=managed",
			}
		}
		if cfg.Readback == "" {
			cfg.Readback = model.ReadbackPostWriteReadback
		}
	case model.CapabilityKindMCP:
		if cfg.Transport == "" {
			if cfg.Endpoint != "" {
				cfg.Transport = "streamable_http"
			} else {
				cfg.Transport = "stdio"
			}
		}
		switch cfg.Transport {
		case "stdio":
			if cfg.Command == "" {
				return model.CapabilityConnectionConfig{}, &Error{
					Status:  http.StatusBadRequest,
					Code:    "invalid_command",
					Message: "stdio mcp capability requires command",
				}
			}
			if cfg.Ownership == "" {
				cfg.Ownership = model.OwnershipManaged
			}
			if cfg.Ownership == model.OwnershipExternal {
				return model.CapabilityConnectionConfig{}, &Error{
					Status:  http.StatusBadRequest,
					Code:    "invalid_ownership",
					Message: "stdio mcp capabilities spawn local child processes and must use ownership=managed",
				}
			}
		case "streamable_http", "sse":
			if cfg.Endpoint == "" {
				return model.CapabilityConnectionConfig{}, &Error{
					Status:  http.StatusBadRequest,
					Code:    "invalid_endpoint",
					Message: fmt.Sprintf("%s mcp capability requires endpoint URL", cfg.Transport),
				}
			}
			if cfg.Ownership == "" {
				cfg.Ownership = model.OwnershipExternal
			}
			if cfg.Ownership == model.OwnershipManaged {
				return model.CapabilityConnectionConfig{}, &Error{
					Status:  http.StatusBadRequest,
					Code:    "invalid_ownership",
					Message: "remote/HTTP MCP endpoint must use ownership=external so Dorothy never kills a user-managed service",
				}
			}
		case "in_memory":
			if cfg.Ownership == "" {
				cfg.Ownership = model.OwnershipExternal
			}
		default:
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_transport",
				Message: fmt.Sprintf("unsupported mcp transport %q (expected stdio, streamable_http, sse, or in_memory)", cfg.Transport),
			}
		}
		if cfg.Readback == "" {
			cfg.Readback = model.ReadbackMCPNotify
		}
	case model.CapabilityKindExternalPage:
		if cfg.Endpoint == "" {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_endpoint",
				Message: "external_page capability requires endpoint URL",
			}
		}
		cfg.Ownership = model.OwnershipExternal
		cfg.Readback = model.ReadbackUnobservable
	}

	if cfg.Ownership != model.OwnershipManaged && cfg.Ownership != model.OwnershipExternal {
		return model.CapabilityConnectionConfig{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_ownership",
			Message: fmt.Sprintf("ownership must be managed or external; got %q", cfg.Ownership),
		}
	}

	for i := range cfg.CredentialRefs {
		envName := strings.TrimSpace(cfg.CredentialRefs[i].EnvVar)
		if !validEnvVarRe.MatchString(envName) {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_credential_ref",
				Message: fmt.Sprintf("credential_refs[%d].env_var %q must be a valid environment variable name (plaintext secrets are forbidden)", i, envName),
			}
		}
		if model.IsForbiddenCapabilityCredentialEnv(envName) {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusForbidden,
				Code:    "forbidden_credential_ref",
				Message: fmt.Sprintf("Dorothy internal auth env %q cannot be granted to external capabilities", envName),
			}
		}
		cfg.CredentialRefs[i].EnvVar = envName
		cfg.CredentialRefs[i].Account = strings.TrimSpace(cfg.CredentialRefs[i].Account)
		cfg.CredentialRefs[i].Kind = strings.TrimSpace(cfg.CredentialRefs[i].Kind)
	}

	if cfg.TimeoutMS <= 0 {
		cfg.TimeoutMS = int(defaultCapabilityTimeout / time.Millisecond)
	} else if cfg.TimeoutMS > int(maxCapabilityTimeout/time.Millisecond) {
		cfg.TimeoutMS = int(maxCapabilityTimeout / time.Millisecond)
	}
	if cfg.PollMaxAttempts <= 0 {
		cfg.PollMaxAttempts = defaultPollMaxAttempts
	} else if cfg.PollMaxAttempts > hardPollMaxAttempts {
		cfg.PollMaxAttempts = hardPollMaxAttempts
	}
	if cfg.PollIntervalMS <= 0 {
		cfg.PollIntervalMS = defaultPollIntervalMS
	}
	if cfg.PollBackoffFactor < 1.0 {
		cfg.PollBackoffFactor = defaultPollBackoffFactor
	}

	seenOps := make(map[string]model.CapabilityOperationSpec, len(cfg.Operations))
	for i := range cfg.Operations {
		op := &cfg.Operations[i]
		op.Name = strings.ToLower(strings.TrimSpace(op.Name))
		if !validAliasRe.MatchString(op.Name) {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_operation_name",
				Message: fmt.Sprintf("operation name %q must match [a-z0-9][a-z0-9_-]{0,47}", op.Name),
			}
		}
		if _, dup := seenOps[op.Name]; dup {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "duplicate_operation",
				Message: fmt.Sprintf("duplicate operation %q on connection %q", op.Name, cfg.Name),
			}
		}
		if op.Exposure == "" {
			op.Exposure = model.ExposureOnDemand
		}
		switch op.Exposure {
		case model.ExposureAlways, model.ExposureOnDemand, model.ExposureDisabled:
		default:
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_exposure",
				Message: fmt.Sprintf("operation %q has invalid exposure %q", op.Name, op.Exposure),
			}
		}
		if cfg.Kind == model.CapabilityKindMCP && strings.TrimSpace(op.ToolName) == "" {
			op.ToolName = op.Name
		}
		op.ReadbackOperation = strings.ToLower(strings.TrimSpace(op.ReadbackOperation))
		seenOps[op.Name] = *op
	}

	// Validate ReadbackOperation references a read-only operation on the same connection.
	for _, op := range cfg.Operations {
		if op.ReadbackOperation == "" {
			continue
		}
		rb, exists := seenOps[op.ReadbackOperation]
		if !exists {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_readback_operation",
				Message: fmt.Sprintf("operation %q references unknown readback_operation %q", op.Name, op.ReadbackOperation),
			}
		}
		if rb.Mutating {
			return model.CapabilityConnectionConfig{}, &Error{
				Status:  http.StatusBadRequest,
				Code:    "invalid_readback_operation",
				Message: fmt.Sprintf("readback_operation %q for %q must be read-only (mutating=false)", rb.Name, op.Name),
			}
		}
	}

	return cfg, nil
}

func validateOperationInputBoundary(op model.CapabilityOperationSpec, input map[string]any) *Error {
	for _, reqKey := range op.RequiredArgs {
		k := strings.TrimSpace(reqKey)
		if k == "" {
			continue
		}
		val, ok := input[k]
		if !ok || isEmptyValue(val) {
			return &Error{
				Status:  http.StatusBadRequest,
				Code:    "missing_required_arg",
				Message: fmt.Sprintf("required input field %q is missing for operation %q (never guessed)", k, op.Name),
			}
		}
	}
	if len(op.AllowedArgs) > 0 && len(input) > 0 {
		for k := range input {
			if !slices.Contains(op.AllowedArgs, k) {
				return &Error{
					Status:  http.StatusBadRequest,
					Code:    "unknown_arg",
					Message: fmt.Sprintf("unknown input field %q is outside allowed_args %v for operation %q", k, op.AllowedArgs, op.Name),
				}
			}
		}
	}
	return nil
}

func connectionEndpointChanged(a, b model.CapabilityConnectionConfig) bool {
	if a.Kind != b.Kind || a.Transport != b.Transport || a.Command != b.Command || a.Endpoint != b.Endpoint || a.Ownership != b.Ownership {
		return true
	}
	return !slices.Equal(a.BaseArgs, b.BaseArgs)
}

func cloneConnectionConfig(in model.CapabilityConnectionConfig) model.CapabilityConnectionConfig {
	out := in
	out.BaseArgs = slices.Clone(in.BaseArgs)
	out.CredentialRefs = slices.Clone(in.CredentialRefs)
	if len(in.Operations) > 0 {
		out.Operations = make([]model.CapabilityOperationSpec, len(in.Operations))
		for i, op := range in.Operations {
			opCopy := op
			opCopy.CLIArgs = slices.Clone(op.CLIArgs)
			opCopy.RequiredArgs = slices.Clone(op.RequiredArgs)
			opCopy.AllowedArgs = slices.Clone(op.AllowedArgs)
			opCopy.ExpectedFields = slices.Clone(op.ExpectedFields)
			if op.RevokedAt != nil {
				t := *op.RevokedAt
				opCopy.RevokedAt = &t
			}
			out.Operations[i] = opCopy
		}
	}
	return out
}

func cloneWaitRecord(in model.CapabilityWaitRecord) model.CapabilityWaitRecord {
	out := in
	out.Args = slices.Clone(in.Args)
	out.Condition.RequiredApprovers = slices.Clone(in.Condition.RequiredApprovers)
	if in.Input != nil {
		raw, _ := json.Marshal(in.Input)
		var cp map[string]any
		_ = json.Unmarshal(raw, &cp)
		out.Input = cp
	}
	if in.NextCheckAt != nil {
		t := *in.NextCheckAt
		out.NextCheckAt = &t
	}
	if in.LastConfirmedAt != nil {
		t := *in.LastConfirmedAt
		out.LastConfirmedAt = &t
	}
	return out
}

func resolveCLIExecutable(cmd string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", errors.New("empty command")
	}
	if strings.ContainsAny(cmd, `/\`) || filepath.IsAbs(cmd) {
		st, err := os.Stat(cmd)
		if err != nil {
			return "", err
		}
		if st.IsDir() {
			return "", fmt.Errorf("%q is a directory", cmd)
		}
		return cmd, nil
	}
	return exec.LookPath(cmd)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isEmptyValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func parseWaitSeq(id string) (uint64, bool) {
	if !strings.HasPrefix(id, "wait-") {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "wait-"), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
