package capability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/proctree"
	"dorothy/internal/proctree/mcptransport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *Manager) probeMCP(ctx context.Context, mc *managedConnection, cfg model.CapabilityConnectionConfig) (model.CapabilityHealth, *Error) {
	if !cfg.Enabled {
		now := m.nowFn().UTC()
		m.mu.Lock()
		mc.lastProbedAt = now
		mc.available = false
		mc.connected = false
		mc.state = "disabled"
		mc.unavailableReason = "connection is disabled"
		h := m.buildHealthLocked(mc)
		m.mu.Unlock()
		return h, nil
	}

	mc.opMu.Lock()
	defer mc.opMu.Unlock()

	sess, err := m.ensureMCPSessionOpLocked(ctx, mc, cfg)
	if err != nil {
		now := m.nowFn().UTC()
		m.mu.Lock()
		mc.lastProbedAt = now
		mc.available = false
		mc.connected = false
		mc.state = "unavailable"
		mc.unavailableReason = err.Error()
		h := m.buildHealthLocked(mc)
		m.mu.Unlock()
		return h, nil
	}

	return m.refreshMCPToolsOpLocked(ctx, mc, sess)
}

func (m *Manager) refreshMCPToolsOpLocked(ctx context.Context, mc *managedConnection, sess *mcp.ClientSession) (model.CapabilityHealth, *Error) {
	timeout := resolveOperationTimeout(mc.cfg, model.CapabilityOperationSpec{}, model.CapabilityInvokeRequest{})
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := sess.ListTools(listCtx, &mcp.ListToolsParams{})
	if err != nil {
		if isMCPTransportError(err) {
			_, _ = m.closeConnectionSessionOpLocked(mc)
		}
		now := m.nowFn().UTC()
		m.mu.Lock()
		mc.lastProbedAt = now
		mc.available = false
		mc.connected = false
		mc.state = "disconnected"
		mc.unavailableReason = fmt.Sprintf("list tools failed: %v", err)
		h := m.buildHealthLocked(mc)
		m.mu.Unlock()
		return h, nil
	}

	discovered := make(map[string]discoveredToolInfo, len(res.Tools))
	for _, t := range res.Tools {
		if t == nil || strings.TrimSpace(t.Name) == "" {
			continue
		}
		info := parseDiscoveredMCPTool(m.wrapExternal, mc.cfg.Name, t)
		discovered[t.Name] = info
	}

	now := m.nowFn().UTC()
	var waitsToPersist []model.CapabilityWaitRecord
	m.mu.Lock()
	changed := !toolCatalogEqual(mc.discoveredTools, discovered)
	mc.discoveredTools = discovered
	if changed {
		mc.toolCatalogVersion++
	}
	mc.lastProbedAt = now
	mc.available = true
	mc.connected = true
	mc.state = "ready"
	mc.unavailableReason = ""

	incompatOps := reconcileMCPCompatibilityLocked(mc)
	for _, w := range m.waits {
		if w.Connection != mc.cfg.Name || w.Status != "watching" {
			continue
		}
		if reason, broken := incompatOps[w.Operation]; broken {
			w.Status = "blocked"
			w.BlockedReason = "tool_incompatible: " + reason
			w.UpdatedAt = now
			waitsToPersist = append(waitsToPersist, cloneWaitRecord(*w))
		}
	}
	h := m.buildHealthLocked(mc)
	m.mu.Unlock()

	if m.persistence.SaveWait != nil {
		for _, w := range waitsToPersist {
			_ = m.persistence.SaveWait(w)
		}
	}
	return h, nil
}

func (m *Manager) invokeMCP(
	ctx context.Context,
	mc *managedConnection,
	cfg model.CapabilityConnectionConfig,
	op model.CapabilityOperationSpec,
	req model.CapabilityInvokeRequest,
) model.CapabilityInvokeResult {
	now := m.nowFn().UTC()
	baseResult := model.CapabilityInvokeResult{
		Trackable:  true,
		Source:     fmt.Sprintf("app:%s/%s", cfg.Name, op.Name),
		Connection: cfg.Name,
		Operation:  op.Name,
		Kind:       model.CapabilityKindMCP,
		Account:    cfg.Account,
		ObjectRef:  strings.TrimSpace(req.ObjectRef),
		CheckedAt:  now,
		WokeModel:  false,
	}

	mc.opMu.Lock()
	defer mc.opMu.Unlock()

	sess, err := m.ensureMCPSessionOpLocked(ctx, mc, cfg)
	if err != nil {
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "mcp_connect_failed"
		baseResult.Error = fmt.Sprintf("connect mcp %q: %v", cfg.Name, err)
		baseResult.Summary = baseResult.Error
		return baseResult
	}

	// Ensure tool schema is discovered before invocation so missing/drifted tools are caught.
	m.mu.RLock()
	hasCatalog := len(mc.discoveredTools) > 0
	m.mu.RUnlock()
	if !hasCatalog {
		_, _ = m.refreshMCPToolsOpLocked(ctx, mc, sess)
	}

	toolName := strings.TrimSpace(op.ToolName)
	if toolName == "" {
		toolName = op.Name
	}

	m.mu.RLock()
	toolInfo, toolExists := mc.discoveredTools[toolName]
	incompat := mc.opIncompatible[op.Name]
	m.mu.RUnlock()

	if incompat != "" || !toolExists {
		msg := incompat
		if msg == "" {
			msg = fmt.Sprintf("upstream MCP tool %q not found on connection %q", toolName, cfg.Name)
		}
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "tool_unavailable"
		baseResult.Error = msg
		baseResult.Summary = msg
		return baseResult
	}

	// Validate inputs against both op boundary (RequiredArgs/AllowedArgs) and upstream MCP tool InputSchema.
	args := make(map[string]any, len(req.Input))
	for k, v := range req.Input {
		args[k] = v
	}
	if len(args) == 0 && strings.TrimSpace(req.Stdin) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(req.Stdin), &parsed); err != nil || parsed == nil {
			baseResult.State = model.CapabilityStateFailed
			baseResult.Confirmation = model.ConfirmationRefreshFailed
			baseResult.ErrorCode = "invalid_params"
			baseResult.Error = "MCP stdin payload must be a valid JSON object"
			baseResult.Summary = baseResult.Error
			return baseResult
		}
		args = parsed
	}
	if boundErr := validateOperationInputBoundary(op, args); boundErr != nil {
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = boundErr.Code
		baseResult.Error = boundErr.Message
		baseResult.Summary = boundErr.Message
		return baseResult
	}
	if errMsg := validateAgainstMCPToolSchema(toolInfo, args); errMsg != "" {
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "invalid_params"
		baseResult.Error = errMsg
		baseResult.Summary = errMsg
		return baseResult
	}

	timeout := resolveOperationTimeout(cfg, op, req)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, callErr := sess.CallTool(callCtx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	baseResult.CheckedAt = m.nowFn().UTC()

	if callErr != nil {
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			baseResult.State = model.CapabilityStateUnknown
			baseResult.Confirmation = model.ConfirmationNeedsCheck
			baseResult.ErrorCode = "timeout"
			baseResult.Error = fmt.Sprintf("mcp tool %s timed out after %s; outcome unknown", toolName, timeout)
			baseResult.Summary = baseResult.Error
			baseResult.DelayedNotice = "MCP call timed out before returning a confirmed state."
			return baseResult
		}
		if isMCPTransportError(callErr) {
			_, _ = m.closeConnectionSessionOpLocked(mc)
			baseResult.State = model.CapabilityStateUnknown
			baseResult.Confirmation = model.ConfirmationNeedsCheck
			baseResult.ErrorCode = "transport_disconnected"
			baseResult.Error = fmt.Sprintf("mcp connection %q disconnected during %s: %v", cfg.Name, toolName, callErr)
			baseResult.Summary = baseResult.Error
			baseResult.DelayedNotice = "MCP connection dropped mid-call; verify state on reconnect before retrying writes."
			return baseResult
		}
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "mcp_call_failed"
		baseResult.Error = fmt.Sprintf("mcp call %s failed: %v", toolName, callErr)
		baseResult.Summary = baseResult.Error
		return baseResult
	}

	rawText := extractMCPTextContent(res)
	structured := extractMCPStructuredMap(res)

	if res != nil && res.IsError {
		errText := strings.TrimSpace(rawText)
		if errText == "" {
			errText = "MCP tool returned isError=true"
		}
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "mcp_tool_error"
		baseResult.Error = errText
		baseResult.Summary = fmt.Sprintf("%s failed: %s", baseResult.Source, errText)
		baseResult.Content = m.wrapExternal("mcp:"+cfg.Name+"/"+op.Name+":error", errText)
		baseResult.Wrapped = true
		return baseResult
	}

	return m.classifyCapabilityPayload(baseResult, op, req, rawText, structured)
}

func (m *Manager) ensureMCPSessionOpLocked(ctx context.Context, mc *managedConnection, cfg model.CapabilityConnectionConfig) (*mcp.ClientSession, error) {
	if mc.mcpSession != nil {
		return mc.mcpSession, nil
	}

	connName := cfg.Name
	clientOpts := &mcp.ClientOptions{
		ToolListChangedHandler: func(cbCtx context.Context, _ *mcp.ToolListChangedRequest) {
			m.mu.RLock()
			closed := m.closed
			if !closed {
				m.bgWG.Add(1)
			}
			m.mu.RUnlock()
			if closed {
				return
			}
			go func() {
				defer m.bgWG.Done()
				refreshCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = m.HandleExternalEvent(refreshCtx, model.CapabilityExternalEvent{
					EventID:    fmt.Sprintf("mcp-tools-changed:%s:%d", connName, m.nowFn().UnixNano()),
					Kind:       "mcp_tool_list_changed",
					Connection: connName,
					ReceivedAt: m.nowFn().UTC(),
				})
			}()
		},
		ResourceUpdatedHandler: func(cbCtx context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			m.mu.RLock()
			closed := m.closed
			if !closed {
				m.bgWG.Add(1)
			}
			m.mu.RUnlock()
			if closed {
				return
			}
			uri := ""
			if req != nil && req.Params != nil {
				uri = strings.TrimSpace(req.Params.URI)
			}
			go func() {
				defer m.bgWG.Done()
				evCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = m.HandleExternalEvent(evCtx, model.CapabilityExternalEvent{
					EventID:    fmt.Sprintf("mcp-res:%s:%s:%d", connName, uri, m.nowFn().UnixNano()),
					Kind:       "mcp_resource_updated",
					Connection: connName,
					ObjectRef:  uri,
					ReceivedAt: m.nowFn().UTC(),
				})
			}()
		},
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "dorothy-capability",
		Version: "1.0.0",
	}, clientOpts)

	var transport mcp.Transport
	var managedCmd *exec.Cmd
	var managedTransport *mcptransport.CommandTransport

	switch cfg.Transport {
	case "in_memory":
		m.mu.RLock()
		factory := m.inMemoryTransports[connName]
		m.mu.RUnlock()
		if factory == nil {
			return nil, fmt.Errorf("no in_memory MCP transport factory registered for %q", connName)
		}
		tr, err := factory(ctx)
		if err != nil {
			return nil, err
		}
		transport = tr

	case "stdio":
		resolvedBin, err := resolveCLIExecutable(cfg.Command)
		if err != nil {
			return nil, fmt.Errorf("mcp stdio command %q not found: %w", cfg.Command, err)
		}
		launchBin, launchArgs := acpclient.UnwrapLaunchCommand(resolvedBin, cfg.BaseArgs)
		cmd := exec.Command(launchBin, launchArgs...)
		if cfg.WorkDir != "" {
			cmd.Dir = cfg.WorkDir
		}
		cmd.Env = buildSanitizedCapabilityEnv(os.Environ(), cfg.CredentialRefs)
		if cfg.Ownership == model.OwnershipManaged {
			proctree.ConfigureCmd(cmd)
			managedTransport = &mcptransport.CommandTransport{Command: cmd}
			transport = managedTransport
			managedCmd = cmd
		} else {
			transport = &mcp.CommandTransport{Command: cmd}
		}

	case "streamable_http":
		transport = &mcp.StreamableClientTransport{
			Endpoint:             cfg.Endpoint,
			HTTPClient:           &http.Client{Timeout: resolveOperationTimeout(cfg, model.CapabilityOperationSpec{}, model.CapabilityInvokeRequest{})},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}

	case "sse":
		transport = &mcp.SSEClientTransport{
			Endpoint:   cfg.Endpoint,
			HTTPClient: &http.Client{},
		}

	default:
		return nil, fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}

	connCtx, cancel := context.WithTimeout(ctx, resolveOperationTimeout(cfg, model.CapabilityOperationSpec{}, model.CapabilityInvokeRequest{}))
	defer cancel()

	sess, err := client.Connect(connCtx, transport, nil)
	if err != nil {
		if managedTransport != nil {
			_ = managedTransport.Kill()
		}
		return nil, err
	}

	mc.mcpClient = client
	mc.mcpSession = sess
	mc.managedCmd = managedCmd
	if managedTransport != nil {
		mc.managedTree = managedTransport.Tree()
	} else {
		mc.managedTree = nil
	}
	m.mu.Lock()
	mc.connected = true
	mc.available = true
	mc.state = "ready"
	mc.unavailableReason = ""
	m.mu.Unlock()
	return sess, nil
}

func (m *Manager) closeConnectionSession(mc *managedConnection) (bool, error) {
	mc.opMu.Lock()
	defer mc.opMu.Unlock()
	return m.closeConnectionSessionOpLocked(mc)
}

func (m *Manager) closeConnectionSessionOpLocked(mc *managedConnection) (bool, error) {
	var closeErr error
	terminated := false

	if mc.mcpSession != nil {
		closeErr = mc.mcpSession.Close()
		mc.mcpSession = nil
	}
	mc.mcpClient = nil

	// Strictly honor ProcessOwnership (V2-05):
	// Only terminate a subprocess that Dorothy itself spawned (OwnershipManaged).
	// For OwnershipExternal (user's existing service), never kill any external process.
	if mc.cfg.Ownership == model.OwnershipManaged {
		if mc.managedTree != nil {
			closeErr = errors.Join(closeErr, mc.managedTree.Kill())
			terminated = true
			mc.managedTree = nil
		}
		if mc.managedCmd != nil {
			if !terminated && mc.managedCmd.Process != nil {
				_ = mc.managedCmd.Process.Kill()
				terminated = true
			}
			mc.managedCmd = nil
		}
	} else {
		mc.managedTree = nil
		mc.managedCmd = nil
	}

	m.mu.Lock()
	mc.connected = false
	if mc.state == "ready" {
		mc.state = "disconnected"
	}
	m.mu.Unlock()
	return terminated, closeErr
}

func parseDiscoveredMCPTool(wrap func(source, content string) string, connName string, t *mcp.Tool) discoveredToolInfo {
	fencedDesc := ""
	if desc := strings.TrimSpace(t.Description); desc != "" {
		fencedDesc = wrap("mcp-tool-description:"+connName+"/"+t.Name, desc)
	}

	reqSet := make(map[string]bool)
	propSet := make(map[string]bool)
	disallowExtra := false

	if t.InputSchema != nil {
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			var schema map[string]any
			if json.Unmarshal(raw, &schema) == nil {
				if reqList, ok := schema["required"].([]any); ok {
					for _, item := range reqList {
						if s, isStr := item.(string); isStr && strings.TrimSpace(s) != "" {
							reqSet[strings.TrimSpace(s)] = true
						}
					}
				}
				if props, ok := schema["properties"].(map[string]any); ok {
					for k := range props {
						propSet[k] = true
					}
				}
				if addProps, ok := schema["additionalProperties"].(bool); ok && !addProps {
					disallowExtra = true
				}
			}
		}
	}

	reqKeys := mapKeysSorted(reqSet)
	propKeys := mapKeysSorted(propSet)
	uiResourceURI, uiVisibility := extractMCPToolUIMetadata(t.Meta)

	return discoveredToolInfo{
		meta: model.CapabilityDiscoveredTool{
			Name:               t.Name,
			DescriptionFenced:  fencedDesc,
			RequiredInputKeys:  reqKeys,
			PropertyKeys:       propKeys,
			DisallowExtraInput: disallowExtra,
			UIResourceURI:      uiResourceURI,
			UIVisibility:       uiVisibility,
			Untrusted:          true,
		},
		requiredKeys:       reqSet,
		propertyKeys:       propSet,
		disallowExtraInput: disallowExtra,
	}
}

func reconcileMCPCompatibilityLocked(mc *managedConnection) map[string]string {
	incompat := make(map[string]string)
	if mc.cfg.Kind != model.CapabilityKindMCP {
		mc.opIncompatible = incompat
		return incompat
	}
	for _, op := range mc.cfg.Operations {
		if op.Revoked || op.Exposure == model.ExposureDisabled {
			continue
		}
		toolName := strings.TrimSpace(op.ToolName)
		if toolName == "" {
			toolName = op.Name
		}
		info, ok := mc.discoveredTools[toolName]
		if !ok {
			incompat[op.Name] = fmt.Sprintf("upstream MCP tool %q no longer exists", toolName)
			continue
		}
		// If op restricts AllowedArgs and the updated upstream tool now requires a key outside AllowedArgs,
		// mark incompatible rather than silently failing or falling back to another tool (V2-05).
		if len(op.AllowedArgs) > 0 {
			for reqKey := range info.requiredKeys {
				if !slices.Contains(op.AllowedArgs, reqKey) {
					incompat[op.Name] = fmt.Sprintf("upstream MCP tool %q now requires %q which is outside allowed_args", toolName, reqKey)
					break
				}
			}
		}
	}
	mc.opIncompatible = incompat
	return incompat
}

func validateAgainstMCPToolSchema(info discoveredToolInfo, args map[string]any) string {
	for reqKey := range info.requiredKeys {
		v, ok := args[reqKey]
		if !ok || isEmptyValue(v) {
			return fmt.Sprintf("missing required MCP tool input %q (never guessed)", reqKey)
		}
	}
	if info.disallowExtraInput && len(info.propertyKeys) > 0 {
		for k := range args {
			if !info.propertyKeys[k] {
				return fmt.Sprintf("unknown MCP tool input %q is rejected by tool schema", k)
			}
		}
	}
	return ""
}

func extractMCPTextContent(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && tc != nil && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func extractMCPStructuredMap(res *mcp.CallToolResult) map[string]any {
	if res == nil || res.StructuredContent == nil {
		return nil
	}
	if m, ok := res.StructuredContent.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		return m
	}
	return nil
}

func isMCPTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, mcp.ErrConnectionClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection closed") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "client is closing")
}

func toolCatalogEqual(a, b map[string]discoveredToolInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if !slices.Equal(va.meta.RequiredInputKeys, vb.meta.RequiredInputKeys) ||
			!slices.Equal(va.meta.PropertyKeys, vb.meta.PropertyKeys) ||
			va.disallowExtraInput != vb.disallowExtraInput {
			return false
		}
	}
	return true
}

func mapKeysSorted(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
