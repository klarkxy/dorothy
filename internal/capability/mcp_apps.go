package capability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// MaxMCPAppResourceBytes bounds HTML resource payloads fetched from an MCP server
	// so untrusted or malformed ui:// resources cannot exhaust desktop memory.
	MaxMCPAppResourceBytes = 512 * 1024 // 512 KiB
)

// ValidateMCPAppResourceURI strictly enforces standard MCP Apps `ui://` resource URIs.
// Any non-ui scheme, userinfo, missing host, control characters, or path traversal is rejected.
func ValidateMCPAppResourceURI(rawURI string) (string, error) {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return "", errors.New("mcp app resource URI is empty")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errors.New("mcp app resource URI contains invalid control characters")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid mcp app resource URI: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "ui") {
		return "", fmt.Errorf("mcp app resource URI must use ui:// scheme, got %q", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("mcp app resource URI must not contain userinfo")
	}
	host := strings.ToLower(strings.TrimSpace(u.Host))
	if host == "" {
		return "", errors.New("mcp app resource URI must specify a resource host")
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.RawPath, "..") {
		return "", errors.New("mcp app resource URI must not contain path traversal segments")
	}
	u.Scheme = "ui"
	u.Host = host
	return u.String(), nil
}

// extractMCPToolUIMetadata parses standard MCP Apps metadata from Tool.Meta (`_meta`),
// supporting both `_meta.ui.resourceUri` (spec) and `_meta["ui/resourceUri"]` (draft).
// Only valid `ui://` URIs are accepted; malformed or privileged URIs are dropped.
func extractMCPToolUIMetadata(meta mcp.Meta) (resourceURI string, visibility []string) {
	if len(meta) == 0 {
		return "", nil
	}
	var candidate string
	if uiBlock, ok := meta["ui"].(map[string]any); ok && uiBlock != nil {
		if raw, ok := uiBlock["resourceUri"].(string); ok {
			candidate = raw
		} else if raw, ok := uiBlock["resourceURI"].(string); ok {
			candidate = raw
		}
		if rawVis, ok := uiBlock["visibility"].([]any); ok {
			for _, item := range rawVis {
				if s, isStr := item.(string); isStr {
					s = strings.ToLower(strings.TrimSpace(s))
					if s == "model" || s == "app" {
						visibility = append(visibility, s)
					}
				}
			}
		}
	}
	if candidate == "" {
		if raw, ok := meta["ui/resourceUri"].(string); ok {
			candidate = raw
		}
	}
	if candidate == "" {
		return "", nil
	}
	valid, err := ValidateMCPAppResourceURI(candidate)
	if err != nil {
		return "", nil
	}
	return valid, visibility
}

// isAllowedMCPAppMIMEType checks whether an MCP resource MIME type is an allowed
// standard MCP Apps HTML payload (`text/html;profile=mcp-app` or `text/html`).
func isAllowedMCPAppMIMEType(raw string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		// Standard MCP servers may omit mimeType on inline HTML ui:// resources;
		// caller still validates UTF-8 text and enforces strict CSP sandboxing.
		return true
	}
	base, params, _ := strings.Cut(trimmed, ";")
	if strings.TrimSpace(base) != "text/html" {
		return false
	}
	if strings.TrimSpace(params) == "" {
		return true
	}
	for _, part := range strings.Split(params, ";") {
		k, v, hasEq := strings.Cut(strings.TrimSpace(part), "=")
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if !hasEq {
			continue
		}
		switch k {
		case "profile":
			if v != "mcp-app" {
				return false
			}
		case "charset":
			if v != "utf-8" && v != "utf8" {
				return false
			}
		}
	}
	return true
}

// ReadMCPAppResource fetches and validates a standard MCP Apps `ui://` resource
// from an explicitly registered MCP connection via `resources/read` (V2-06, V2-07).
// It enforces `ui://` URI rules, MIME checks, payload size limits, and timeouts,
// and never invokes any mutating tool or wakes the model.
func (m *Manager) ReadMCPAppResource(ctx context.Context, connName, resourceURI string) (model.MCPAppResource, *Error) {
	cKey := strings.ToLower(strings.TrimSpace(connName))
	if cKey == "" {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "connection name is required",
		}
	}
	normURI, uriErr := ValidateMCPAppResourceURI(resourceURI)
	if uriErr != nil {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "invalid_resource_uri",
			Message: uriErr.Error(),
		}
	}

	m.mu.RLock()
	mc, ok := m.connections[cKey]
	if !ok {
		m.mu.RUnlock()
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusNotFound,
			Code:    "capability_unavailable",
			Message: fmt.Sprintf("managed capability connection %q is not registered", connName),
		}
	}
	cfg := cloneConnectionConfig(mc.cfg)
	// Reject resource reads when every operation advertising normURI (or all
	// registered operations on the connection) has been revoked or disabled.
	var matchedOps, activeMatchedOps, activeAnyOps int
	var revokedReason string
	for _, op := range cfg.Operations {
		opActive := !op.Revoked && op.Exposure != model.ExposureDisabled
		if opActive {
			activeAnyOps++
		}
		toolName := strings.TrimSpace(op.ToolName)
		if toolName == "" {
			toolName = op.Name
		}
		if info, hasTool := mc.discoveredTools[toolName]; hasTool && info.meta.UIResourceURI == normURI {
			matchedOps++
			if opActive {
				activeMatchedOps++
			} else if revokedReason == "" {
				revokedReason = strings.TrimSpace(op.RevokedReason)
			}
		}
	}
	m.mu.RUnlock()

	if cfg.Kind != model.CapabilityKindMCP {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadRequest,
			Code:    "unsupported_kind",
			Message: fmt.Sprintf("connection %q is kind %q, not standard MCP", cKey, cfg.Kind),
		}
	}
	if !cfg.Enabled {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_disabled",
			Message: fmt.Sprintf("capability connection %q is disabled", cKey),
		}
	}
	if (matchedOps > 0 && activeMatchedOps == 0) || (len(cfg.Operations) > 0 && activeAnyOps == 0) {
		msg := fmt.Sprintf("mcp app resource %s on connection %q is revoked or disabled", normURI, cKey)
		if revokedReason != "" {
			msg = fmt.Sprintf("%s: %s", msg, revokedReason)
		}
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusForbidden,
			Code:    "action_revoked",
			Message: msg,
		}
	}

	mc.opMu.Lock()
	defer mc.opMu.Unlock()

	sess, err := m.ensureMCPSessionOpLocked(ctx, mc, cfg)
	if err != nil {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadGateway,
			Code:    "mcp_connect_failed",
			Message: fmt.Sprintf("connect mcp %q for resource %s: %v", cKey, normURI, err),
		}
	}

	timeout := resolveOperationTimeout(cfg, model.CapabilityOperationSpec{}, model.CapabilityInvokeRequest{})
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, readErr := sess.ReadResource(readCtx, &mcp.ReadResourceParams{URI: normURI})
	if readErr != nil {
		if errors.Is(readCtx.Err(), context.DeadlineExceeded) {
			return model.MCPAppResource{}, &Error{
				Status:  http.StatusGatewayTimeout,
				Code:    "resource_timeout",
				Message: fmt.Sprintf("mcp resource %s timed out after %s", normURI, timeout),
			}
		}
		if isMCPTransportError(readErr) {
			_, _ = m.closeConnectionSessionOpLocked(mc)
		}
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadGateway,
			Code:    "resource_read_failed",
			Message: fmt.Sprintf("read mcp app resource %s failed: %v", normURI, readErr),
		}
	}

	if res == nil || len(res.Contents) == 0 {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadGateway,
			Code:    "resource_empty",
			Message: fmt.Sprintf("mcp resource %s returned empty contents", normURI),
		}
	}

	var chosen *mcp.ResourceContents
	for _, c := range res.Contents {
		if c == nil {
			continue
		}
		chosen = c
		break
	}
	if chosen == nil {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadGateway,
			Code:    "resource_empty",
			Message: fmt.Sprintf("mcp resource %s returned nil content entry", normURI),
		}
	}

	if !isAllowedMCPAppMIMEType(chosen.MIMEType) {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusUnprocessableEntity,
			Code:    "unsupported_mime_type",
			Message: fmt.Sprintf("mcp app resource %s has unsupported MIME type %q (expected text/html;profile=mcp-app or text/html)", normURI, chosen.MIMEType),
		}
	}

	htmlText := chosen.Text
	if htmlText == "" && len(chosen.Blob) > 0 {
		if len(chosen.Blob) > MaxMCPAppResourceBytes {
			return model.MCPAppResource{}, &Error{
				Status:  http.StatusRequestEntityTooLarge,
				Code:    "resource_too_large",
				Message: fmt.Sprintf("mcp app resource %s exceeds %d byte limit", normURI, MaxMCPAppResourceBytes),
			}
		}
		if !utf8.Valid(chosen.Blob) {
			return model.MCPAppResource{}, &Error{
				Status:  http.StatusUnprocessableEntity,
				Code:    "invalid_resource_encoding",
				Message: fmt.Sprintf("mcp app resource %s binary blob is not valid UTF-8 HTML", normURI),
			}
		}
		htmlText = string(chosen.Blob)
	}
	if strings.TrimSpace(htmlText) == "" {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusBadGateway,
			Code:    "resource_empty",
			Message: fmt.Sprintf("mcp app resource %s has empty HTML body", normURI),
		}
	}
	if len(htmlText) > MaxMCPAppResourceBytes {
		return model.MCPAppResource{}, &Error{
			Status:  http.StatusRequestEntityTooLarge,
			Code:    "resource_too_large",
			Message: fmt.Sprintf("mcp app resource %s (%d bytes) exceeds %d byte limit", normURI, len(htmlText), MaxMCPAppResourceBytes),
		}
	}

	mimeType := strings.TrimSpace(chosen.MIMEType)
	if mimeType == "" {
		mimeType = "text/html;profile=mcp-app"
	}
	sum := sha256.Sum256([]byte(htmlText))
	digest := hex.EncodeToString(sum[:16])

	cspNote := ""
	if len(chosen.Meta) > 0 {
		if uiMeta, ok := chosen.Meta["ui"].(map[string]any); ok {
			if _, hasCSP := uiMeta["csp"]; hasCSP {
				cspNote = "server_declared_csp_ignored_host_sandbox_enforced"
			}
		}
	}

	return model.MCPAppResource{
		Connection: cKey,
		URI:        normURI,
		MIMEType:   mimeType,
		HTML:       htmlText,
		Digest:     digest,
		ByteSize:   len(htmlText),
		CSPNote:    cspNote,
		FetchedAt:  m.nowFn().UTC(),
	}, nil
}

// OperationSpec returns a copy of the registered CapabilityOperationSpec and
// connection config (if present) for building parameter forms and readback policies.
func (m *Manager) OperationSpec(connName, opName string) (model.CapabilityConnectionConfig, model.CapabilityOperationSpec, model.CapabilityDiscoveredTool, bool) {
	cKey := strings.ToLower(strings.TrimSpace(connName))
	oKey := strings.ToLower(strings.TrimSpace(opName))
	m.mu.RLock()
	defer m.mu.RUnlock()
	mc, ok := m.connections[cKey]
	if !ok {
		return model.CapabilityConnectionConfig{}, model.CapabilityOperationSpec{}, model.CapabilityDiscoveredTool{}, false
	}
	cfg := cloneConnectionConfig(mc.cfg)
	for _, op := range cfg.Operations {
		if op.Name == oKey {
			toolName := strings.TrimSpace(op.ToolName)
			if toolName == "" {
				toolName = op.Name
			}
			var disc model.CapabilityDiscoveredTool
			if info, hasTool := mc.discoveredTools[toolName]; hasTool {
				disc = info.meta
			}
			return cfg, op, disc, true
		}
	}
	return cfg, model.CapabilityOperationSpec{}, model.CapabilityDiscoveredTool{}, false
}
