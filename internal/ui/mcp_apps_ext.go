package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

const (
	// MCPExtAppsProtocolVersion pins the supported standard MCP Apps
	// (@modelcontextprotocol/ext-apps / SEP-1865) JSON-RPC protocol version.
	MCPExtAppsProtocolVersion = "2026-01-26"
	MCPExtAppsJSONRPCVersion  = "2.0"

	MCPExtAppsHostName    = "dorothy"
	MCPExtAppsHostVersion = "0.2.0"

	// Standard MCP Apps (ext-apps) JSON-RPC methods supported by Dorothy.
	// Unlisted methods (e.g. ui/open-link, ui/download-file, ui/message,
	// ui/update-model-context, filesystem, IPC, shell, memory, queue writes)
	// are explicitly unsupported and rejected fail-closed.
	MCPExtMethodUIInitialize         = "ui/initialize"
	MCPExtMethodUIInitialized        = "ui/notifications/initialized"
	MCPExtMethodUIRequestDisplayMode = "ui/request-display-mode"
	MCPExtMethodUISizeChanged        = "ui/notifications/size-changed"
	MCPExtMethodToolsCall            = "tools/call"

	// Host -> Guest standard MCP Apps JSON-RPC notifications.
	MCPExtMethodToolInput          = "ui/notifications/tool-input"
	MCPExtMethodToolResult         = "ui/notifications/tool-result"
	MCPExtMethodHostContextChanged = "ui/notifications/host-context-changed"

	// Standard JSON-RPC 2.0 + Dorothy host error codes.
	mcpExtErrParseError      = -32700
	mcpExtErrInvalidRequest  = -32600
	mcpExtErrMethodNotFound  = -32601
	mcpExtErrInvalidParams   = -32602
	mcpExtErrInternal        = -32603
	mcpExtErrChannelRevoked  = -32000
	mcpExtErrForbidden       = -32001
	mcpExtErrPayloadTooLarge = -32002

	maxMCPExtAuditEntries = 256
)

// MCPExtDisplayMode represents standard @modelcontextprotocol/ext-apps display modes.
// Dorothy exclusively grants "inline" mapped to its single active right-side panel
// (wide) or narrow-screen overlay (narrow) per plan/p2-app-runtime/apps.md §3.
type MCPExtDisplayMode string

const (
	MCPExtDisplayModeInline     MCPExtDisplayMode = "inline"
	MCPExtDisplayModeFullscreen MCPExtDisplayMode = "fullscreen"
	MCPExtDisplayModePiP        MCPExtDisplayMode = "pip"
)

// DorothyLayoutMode identifies Dorothy's concrete container presentation for an
// inline MCP App view (apps.md §3: right-side single active panel vs narrow overlay).
type DorothyLayoutMode string

const (
	DorothyLayoutSidePanel     DorothyLayoutMode = "side_panel"
	DorothyLayoutNarrowOverlay DorothyLayoutMode = "narrow_overlay"
)

// MCPAppHostAppearance is the read-only host appearance projection synced to
// mounted `ui://` MCP Apps views. It strictly omits IPC endpoints, credentials,
// and full AppConfig fields.
type MCPAppHostAppearance struct {
	ThemePreference string `json:"themePreference"` // "light" | "dark" | "system"
	Theme           string `json:"theme"`           // resolved "light" | "dark"
	Dark            bool   `json:"dark"`
	FontSize        int    `json:"fontSize"`
	FontFamily      string `json:"fontFamily"`
	FontStack       string `json:"-"`
}

func normalizeThemePreference(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "light":
		return "light"
	case "dark":
		return "dark"
	default:
		return "system"
	}
}

// BuildMCPAppHostAppearance constructs a normalized, clamped read-only
// MCPAppHostAppearance from Dorothy's config fields and resolved system dark flag.
func BuildMCPAppHostAppearance(themePref string, systemDark bool, fontSize int, fontFamilyPref string) MCPAppHostAppearance {
	pref := normalizeThemePreference(themePref)
	dark := systemDark
	switch pref {
	case "dark":
		dark = true
	case "light":
		dark = false
	}
	theme := "light"
	if dark {
		theme = "dark"
	}
	opt := resolveChatFontOption(fontFamilyPref)
	return MCPAppHostAppearance{
		ThemePreference: pref,
		Theme:           theme,
		Dark:            dark,
		FontSize:        model.ClampFontSize(fontSize),
		FontFamily:      opt.label,
		FontStack:       opt.stack,
	}
}

func defaultMCPAppHostAppearance() MCPAppHostAppearance {
	return BuildMCPAppHostAppearance("system", false, model.DefaultFontSize, "")
}

// MCPExtAppImplementation identifies a guest app or the Dorothy host in `ui/initialize`.
type MCPExtAppImplementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// MCPExtAppCapabilities captures guest capabilities sent in `ui/initialize`.
type MCPExtAppCapabilities struct {
	AvailableDisplayModes []string       `json:"availableDisplayModes,omitempty"`
	Tools                 map[string]any `json:"tools,omitempty"`
}

// MCPExtAppServerToolsCapability declares host-proxied `tools/call` support.
type MCPExtAppServerToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

// MCPExtAppHostCapabilities declares the strict, least-privilege capabilities
// Dorothy grants to mounted standard MCP Apps views. Privileged capabilities
// (openLinks, downloadFile, message, updateModelContext, filesystem, IPC) are
// intentionally omitted (nil).
type MCPExtAppHostCapabilities struct {
	ServerTools *MCPExtAppServerToolsCapability `json:"serverTools,omitempty"`
}

// MCPExtAppContainerDimensions describes bounded container geometry for the
// active side panel or narrow overlay (D47 460x780).
type MCPExtAppContainerDimensions struct {
	MaxWidth  int `json:"maxWidth"`
	MaxHeight int `json:"maxHeight"`
}

// MCPExtAppHostStyles provides standard @modelcontextprotocol/ext-apps CSS
// custom property tokens matching Dorothy's active theme and FontSize.
type MCPExtAppHostStyles struct {
	Variables map[string]string `json:"variables,omitempty"`
}

// MCPExtAppToolSummary is the non-sensitive tool identity metadata exposed in hostContext.
type MCPExtAppToolSummary struct {
	Name string `json:"name"`
}

// MCPExtAppToolInfo wraps toolInfo per @modelcontextprotocol/ext-apps McpUiHostContext.
type MCPExtAppToolInfo struct {
	Tool MCPExtAppToolSummary `json:"tool"`
}

// MCPExtAppHostContext is the read-only host environment context returned in
// `ui/initialize` and pushed incrementally via `ui/notifications/host-context-changed`.
type MCPExtAppHostContext struct {
	Theme                 string                        `json:"theme,omitempty"`
	ThemePreference       string                        `json:"themePreference,omitempty"`
	FontSize              int                           `json:"fontSize,omitempty"`
	FontFamily            string                        `json:"fontFamily,omitempty"`
	DisplayMode           MCPExtDisplayMode             `json:"displayMode,omitempty"`
	AvailableDisplayModes []MCPExtDisplayMode           `json:"availableDisplayModes,omitempty"`
	LayoutMode            DorothyLayoutMode             `json:"layoutMode,omitempty"`
	SingleActivePanel     *bool                         `json:"singleActivePanel,omitempty"`
	Platform              string                        `json:"platform,omitempty"`
	ContainerDimensions   *MCPExtAppContainerDimensions `json:"containerDimensions,omitempty"`
	Styles                *MCPExtAppHostStyles          `json:"styles,omitempty"`
	ToolInfo              *MCPExtAppToolInfo            `json:"toolInfo,omitempty"`
}

// MCPExtAppInitializeParams is the standard payload of `ui/initialize`.
type MCPExtAppInitializeParams struct {
	ProtocolVersion string                  `json:"protocolVersion"`
	AppInfo         MCPExtAppImplementation `json:"appInfo"`
	AppCapabilities MCPExtAppCapabilities   `json:"appCapabilities,omitempty"`
}

// MCPExtAppInitializeResult is the standard host response to `ui/initialize`.
type MCPExtAppInitializeResult struct {
	ProtocolVersion  string                    `json:"protocolVersion"`
	HostInfo         MCPExtAppImplementation   `json:"hostInfo"`
	HostCapabilities MCPExtAppHostCapabilities `json:"hostCapabilities"`
	HostContext      MCPExtAppHostContext      `json:"hostContext"`
}

// MCPExtDisplayModeRequest is the payload of `ui/request-display-mode`.
type MCPExtDisplayModeRequest struct {
	Mode string `json:"mode"`
}

// MCPExtDisplayModeResult is the standard McpUiRequestDisplayModeResult response
// carrying the actually applied mode plus explicit rejection/fallback metadata
// when an out-of-bounds mode (fullscreen, pip, popup, window, etc.) is requested.
type MCPExtDisplayModeResult struct {
	Mode              MCPExtDisplayMode `json:"mode"`
	Accepted          bool              `json:"accepted"`
	Rejected          bool              `json:"rejected,omitempty"`
	RequestedMode     string            `json:"requestedMode,omitempty"`
	FallbackMode      MCPExtDisplayMode `json:"fallbackMode,omitempty"`
	Reason            string            `json:"reason,omitempty"`
	LayoutMode        DorothyLayoutMode `json:"layoutMode"`
	SingleActivePanel bool              `json:"singleActivePanel"`
}

// MCPExtAppToolCallParams is the standard MCP `tools/call` parameter payload
// sent by unmodified @modelcontextprotocol/ext-apps views.
type MCPExtAppToolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// MCPExtAppContentBlock represents a standard MCP content block in CallToolResult.
type MCPExtAppContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// MCPExtAppCallToolResult is the standard MCP CallToolResult returned for `tools/call`
// and delivered in `ui/notifications/tool-result`.
type MCPExtAppCallToolResult struct {
	Content           []MCPExtAppContentBlock `json:"content"`
	StructuredContent map[string]any          `json:"structuredContent,omitempty"`
	IsError           bool                    `json:"isError,omitempty"`
}

// MCPExtAppJSONRPCError is a JSON-RPC 2.0 error object.
type MCPExtAppJSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// MCPExtAppJSONRPCMessage represents an incoming or outgoing JSON-RPC 2.0
// request, response, or notification over PostMessageTransport.
type MCPExtAppJSONRPCMessage struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      json.RawMessage        `json:"id,omitempty"`
	Method  string                 `json:"method,omitempty"`
	Params  json.RawMessage        `json:"params,omitempty"`
	Result  any                    `json:"result,omitempty"`
	Error   *MCPExtAppJSONRPCError `json:"error,omitempty"`
}

// MCPExtAppSessionHandle binds a WebView message source strictly on the host
// side to a specific (ViewID, NavEpoch, Origin, ChannelToken) without requiring
// unmodified @modelcontextprotocol/ext-apps guest pages to carry Dorothy tokens.
type MCPExtAppSessionHandle struct {
	ViewID       string
	NavEpoch     uint64
	Origin       string
	ChannelToken string
}

// MCPExtAppSessionState exposes read-only lifecycle diagnostics for one mounted
// standard MCP Apps view session.
type MCPExtAppSessionState struct {
	ViewID               string                  `json:"view_id"`
	AppID                string                  `json:"app_id"`
	NavEpoch             uint64                  `json:"nav_epoch"`
	Origin               string                  `json:"origin"`
	ProtocolVersion      string                  `json:"protocol_version"`
	GuestAppInfo         MCPExtAppImplementation `json:"guest_app_info"`
	HandshakeCompleted   bool                    `json:"handshake_completed"`
	Initialized          bool                    `json:"initialized"`
	InitialResultPushed  bool                    `json:"initial_result_pushed"`
	DisplayMode          MCPExtDisplayMode       `json:"display_mode"`
	LayoutMode           DorothyLayoutMode       `json:"layout_mode"`
	FallbackDisplayMode  bool                    `json:"fallback_display_mode,omitempty"`
	ContextUpdatesPushed int                     `json:"context_updates_pushed"`
	ToolResultsPushed    int                     `json:"tool_results_pushed"`
}

// MCPExtAppAuditEntry records ext-apps handshake, displayMode, tool, and
// security-rejection events without ever logging ChannelToken or Core grants.
type MCPExtAppAuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	ViewID    string    `json:"view_id"`
	NavEpoch  uint64    `json:"nav_epoch"`
	Origin    string    `json:"origin"`
	Method    string    `json:"method"`
	Target    string    `json:"target,omitempty"`
	Allowed   bool      `json:"allowed"`
	Code      string    `json:"code"`
	Reason    string    `json:"reason,omitempty"`
}

type mcpExtAppSession struct {
	viewID               string
	appID                string
	navEpoch             uint64
	origin               string
	protocolVersion      string
	guestAppInfo         MCPExtAppImplementation
	handshakeCompleted   bool
	initialized          bool
	initialResultPushed  bool
	displayMode          MCPExtDisplayMode
	layoutMode           DorothyLayoutMode
	fallbackDisplayMode  bool
	contextUpdatesPushed int
	toolResultsPushed    int
}

func (s *mcpExtAppSession) snapshot() MCPExtAppSessionState {
	return MCPExtAppSessionState{
		ViewID:               s.viewID,
		AppID:                s.appID,
		NavEpoch:             s.navEpoch,
		Origin:               s.origin,
		ProtocolVersion:      s.protocolVersion,
		GuestAppInfo:         s.guestAppInfo,
		HandshakeCompleted:   s.handshakeCompleted,
		Initialized:          s.initialized,
		InitialResultPushed:  s.initialResultPushed,
		DisplayMode:          s.displayMode,
		LayoutMode:           s.layoutMode,
		FallbackDisplayMode:  s.fallbackDisplayMode,
		ContextUpdatesPushed: s.contextUpdatesPushed,
		ToolResultsPushed:    s.toolResultsPushed,
	}
}

func colorToCSS(c ui.Color) string {
	if c.A == 255 {
		return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
	}
	return fmt.Sprintf("rgba(%d, %d, %d, %.3f)", c.R, c.G, c.B, float64(c.A)/255.0)
}

// BuildMCPExtAppHostStyles maps Dorothy's active palette, 3-tier trust domain
// tokens, FontSize, and FontFamily to standard @modelcontextprotocol/ext-apps
// CSS variables while preserving backward-compatible keys.
func BuildMCPExtAppHostStyles(app MCPAppHostAppearance) *MCPExtAppHostStyles {
	p := paletteFor(app.Dark)
	sysTok := trustDomainTokensForPalette(TrustDomainSystem, p)
	mcpTok := trustDomainTokensForPalette(TrustDomainMCP, p)
	sbxTok := trustDomainTokensForPalette(TrustDomainExternalSandbox, p)
	selTok := selectionAccentTokensForPalette(p)
	offTok := offlineResilienceTokensForPalette(p)
	swOffTrack, swKnob := uiSwitchPillColors(false, false, p)
	swOnTrack, swOnKnob := uiSwitchPillColors(true, false, p)

	fs := model.ClampFontSize(app.FontSize)
	sm := fs - 2
	if sm < 10 {
		sm = 10
	}
	lg := fs + 2
	stack := strings.TrimSpace(app.FontStack)
	if stack == "" {
		stack = fontUI
	}
	pref := normalizeThemePreference(app.ThemePreference)
	return &MCPExtAppHostStyles{
		Variables: map[string]string{
			// Standard @modelcontextprotocol/ext-apps surface, text, border, accent tokens
			"--color-background-primary":   colorToCSS(p.Canvas),
			"--color-background-secondary": colorToCSS(p.Surface),
			"--color-background-tertiary":  colorToCSS(p.Surface2),
			"--color-user-bubble":          colorToCSS(p.Bubble),
			"--color-on-user-bubble":       colorToCSS(p.OnBubble),
			"--color-text-primary":         colorToCSS(p.Text),
			"--color-text-secondary":       colorToCSS(p.Text2),
			"--color-text-tertiary":        colorToCSS(p.Text3),
			"--color-border-primary":       colorToCSS(p.Line),
			"--color-border-secondary":     colorToCSS(p.LineStrong),
			"--color-control-border":       colorToCSS(p.ControlBorder),
			"--color-accent-primary":       colorToCSS(p.Accent),
			"--color-accent-hover":         colorToCSS(p.AccentHover),
			"--color-accent-secondary":     colorToCSS(p.AccentSoft),
			"--color-on-accent":            colorToCSS(p.OnAccent),
			"--color-on-accent-secondary":  colorToCSS(p.OnAccentSoft),

			// Semantic status & offline resilience tokens (DESIGN.md)
			"--color-success":        colorToCSS(p.Success),
			"--color-on-success":     colorToCSS(p.OnSuccess),
			"--color-success-soft":   colorToCSS(p.SuccessSoft),
			"--color-warning":        colorToCSS(p.Warning),
			"--color-warning-soft":   colorToCSS(p.WarningSoft),
			"--color-warning-banner": colorToCSS(p.WarningBanner),
			"--color-warning-line":   colorToCSS(p.WarningLine),
			"--color-danger":         colorToCSS(p.Danger),
			"--color-on-danger":      colorToCSS(p.OnDanger),
			"--color-danger-soft":    colorToCSS(p.DangerSoft),

			// 3-tier trust domain tokens (System App / MCP App / External Sandbox)
			"--dorothy-trust-system-fg":      colorToCSS(sysTok.Foreground),
			"--dorothy-trust-system-bg":      colorToCSS(sysTok.Background),
			"--dorothy-trust-mcp-fg":         colorToCSS(mcpTok.Foreground),
			"--dorothy-trust-mcp-bg":         colorToCSS(mcpTok.Background),
			"--dorothy-trust-sandbox-fg":     colorToCSS(sbxTok.Foreground),
			"--dorothy-trust-sandbox-bg":     colorToCSS(sbxTok.Background),
			"--dorothy-trust-sandbox-banner": colorToCSS(sbxTok.BannerBg),
			"--dorothy-trust-sandbox-line":   colorToCSS(sbxTok.Border),

			// Bidirectional selection, offline resilience, switch pill & top bar tokens
			"--dorothy-selection-bar":       colorToCSS(selTok.BarColor),
			"--dorothy-selection-bar-width": strconv.Itoa(SelectionBarWidth) + "px",
			"--dorothy-selection-bg":        colorToCSS(selTok.Highlight),
			"--dorothy-selection-fg":        colorToCSS(selTok.BadgeFg),
			"--dorothy-offline-fg":          colorToCSS(offTok.Text),
			"--dorothy-offline-banner":      colorToCSS(offTok.BannerBg),
			"--dorothy-offline-line":        colorToCSS(offTok.BannerBorder),
			"--dorothy-offline-chip":        colorToCSS(offTok.ChipBg),
			"--dorothy-switch-track-on":     colorToCSS(swOnTrack),
			"--dorothy-switch-track-off":    colorToCSS(swOffTrack),
			"--dorothy-switch-knob":         colorToCSS(swKnob),
			"--dorothy-switch-knob-on":      colorToCSS(swOnKnob),
			"--dorothy-topbar-height":       strconv.Itoa(TopBarHeight) + "px",

			// Typography & appearance preferences
			"--font-sans":                stack,
			"--font-mono":                fontMono,
			"--font-text-sm-size":        strconv.Itoa(sm) + "px",
			"--font-text-md-size":        strconv.Itoa(fs) + "px",
			"--font-text-lg-size":        strconv.Itoa(lg) + "px",
			"--dorothy-theme-preference": pref,
			"--dorothy-font-size":        strconv.Itoa(fs) + "px",
		},
	}
}

// mcpExtAppPostMessageShimScript returns the minimal read-only PostMessage
// transport shim injected into sanitized `ui://` documents (after host CSP).
// It exposes zero credentials, zero ChannelTokens, zero CoreViewGrants, and
// zero host IPC handles; all session authentication stays in the Go host.
func mcpExtAppPostMessageShimScript(app MCPAppHostAppearance) string {
	styles := BuildMCPExtAppHostStyles(app)
	initVarsJSON, _ := json.Marshal(styles.Variables)
	safeVars := escapeInlineJSJSON(string(initVarsJSON))
	themeVal := "light"
	if app.Dark {
		themeVal = "dark"
	}
	prefVal := normalizeThemePreference(app.ThemePreference)
	return fmt.Sprintf(`<script id="dorothy-mcp-ext-apps-shim">(function(){
var root=document.documentElement;
if(root){
root.setAttribute("data-theme",%q);
root.setAttribute("data-dorothy-theme-preference",%q);
root.setAttribute("data-dorothy-font-size",%q);
var vars=%s;
for(var k in vars){if(Object.prototype.hasOwnProperty.call(vars,k)){root.style.setProperty(k,vars[k]);}}
}
var outbox=[];
Object.defineProperty(window,"__dorothyMCPOutbox",{value:outbox,writable:false,configurable:false,enumerable:false});
if(window.parent===window){
var origPost=window.postMessage.bind(window);
window.postMessage=function(msg,targetOrigin,transfer){
if(msg&&typeof msg==="object"&&msg.jsonrpc==="2.0"&&typeof msg.method==="string"&&msg.method.indexOf("ui/notifications/tool-")!==0&&msg.method!=="ui/notifications/host-context-changed"){
if(outbox.length<256){outbox.push(msg);}
return;
}
return origPost(msg,targetOrigin,transfer);
};
}
Object.defineProperty(window,"__dorothyDeliverMCPMessage",{value:function(msg){
if(msg&&msg.method==="ui/notifications/host-context-changed"&&msg.params&&root){
if(msg.params.theme){root.setAttribute("data-theme",String(msg.params.theme));}
if(msg.params.themePreference){root.setAttribute("data-dorothy-theme-preference",String(msg.params.themePreference));}
if(msg.params.fontSize){root.setAttribute("data-dorothy-font-size",String(msg.params.fontSize)+"px");}
if(msg.params.styles&&msg.params.styles.variables){
var v=msg.params.styles.variables;
for(var key in v){if(Object.prototype.hasOwnProperty.call(v,key)){root.style.setProperty(key,v[key]);}}
}
}
window.dispatchEvent(new MessageEvent("message",{data:msg,origin:window.location.origin}));
},writable:false,configurable:false,enumerable:false});
})();</script>`,
		themeVal,
		prefVal,
		strconv.Itoa(model.ClampFontSize(app.FontSize))+"px",
		safeVars,
	)
}

func escapeInlineJSJSON(raw string) string {
	s := strings.ReplaceAll(raw, "</", `<\/`)
	s = strings.ReplaceAll(s, "\u2028", `\u2028`)
	s = strings.ReplaceAll(s, "\u2029", `\u2029`)
	return s
}

// SanitizeMCPAppHTMLWithContext wraps a standard MCP Apps `ui://` HTML payload
// with strict host CSP enforcement (always first element in <head>), strips
// comments / <base> / <meta refresh> / server CSP overrides, injects read-only
// Theme & FontSize tokens, initial tool result JSON, and the minimal
// PostMessage transport shim (with zero IPC or Core grant secrets).
func SanitizeMCPAppHTMLWithContext(rawHTML string, res model.MCPAppResource, initial *model.CapabilityInvokeResult, appearance MCPAppHostAppearance) string {
	var initJSON []byte
	if initial != nil {
		canon := ExtractCanonicalBusinessResult(*initial)
		initJSON, _ = json.Marshal(canon)
	}
	initScript := ""
	if len(initJSON) > 0 {
		safeJSON := escapeInlineJSJSON(string(initJSON))
		initScript = fmt.Sprintf(
			`<script id="dorothy-mcp-app-initial-result" type="application/json">%s</script>`,
			safeJSON,
		)
	}
	themeAttr := "light"
	if appearance.Dark {
		themeAttr = "dark"
	}
	themePref := normalizeThemePreference(appearance.ThemePreference)
	fontSize := model.ClampFontSize(appearance.FontSize)
	shimScript := mcpExtAppPostMessageShimScript(appearance)
	hostMeta := fmt.Sprintf(
		"%s\n<meta name=\"dorothy-mcp-app-uri\" content=\"%s\">\n<meta name=\"dorothy-theme\" content=\"%s\">\n<meta name=\"dorothy-theme-preference\" content=\"%s\">\n<meta name=\"dorothy-font-size\" content=\"%d\">%s\n%s",
		MCPAppSandboxCSPMeta,
		html.EscapeString(res.URI),
		themeAttr,
		html.EscapeString(themePref),
		fontSize,
		initScript,
		shimScript,
	)
	return assembleSanitizedMCPAppDocument(rawHTML, hostMeta)
}

// SetExtAppOutboundListener registers an optional host-side observer invoked
// whenever Dorothy delivers a JSON-RPC 2.0 notification (e.g. tool-result or
// host-context-changed) to a mounted `ui://` MCP Apps view.
func (h *MCPAppHost) SetExtAppOutboundListener(fn func(viewID string, msg []byte)) {
	h.mu.Lock()
	h.extOutbound = fn
	h.mu.Unlock()
}

// CurrentAppearance returns the host's current read-only appearance context.
func (h *MCPAppHost) CurrentAppearance() MCPAppHostAppearance {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.appearance.FontSize <= 0 {
		return defaultMCPAppHostAppearance()
	}
	return h.appearance
}

func (h *MCPAppHost) appearanceForMount(proj ViewSnapshotProjection, dark bool) MCPAppHostAppearance {
	h.mu.Lock()
	cur := h.appearance
	h.mu.Unlock()

	themePref := strings.TrimSpace(proj.Theme)
	if themePref == "" {
		themePref = cur.ThemePreference
	}
	fontSize := proj.FontSize
	if fontSize <= 0 {
		fontSize = cur.FontSize
	}
	fontFamily := strings.TrimSpace(proj.FontFamily)
	if fontFamily == "" {
		fontFamily = cur.FontFamily
	}
	app := BuildMCPAppHostAppearance(themePref, dark, fontSize, fontFamily)
	// Respect explicit mount dark override when themePref was empty/system.
	if normalizeThemePreference(themePref) == "system" {
		app.Dark = dark
		if dark {
			app.Theme = "dark"
		} else {
			app.Theme = "light"
		}
	}
	return app
}

// SyncThemeFromConfig updates Dorothy's read-only appearance tokens from
// AppConfig + resolved system dark state and pushes `ui/notifications/host-context-changed`
// to all live, initialized `ui://` views without reloading or rotating NavEpoch.
func (h *MCPAppHost) SyncThemeFromConfig(cfg model.AppConfig, systemDark bool) {
	h.SyncAppearance(BuildMCPAppHostAppearance(cfg.Theme, systemDark, cfg.FontSize, cfg.FontFamily))
}

// SyncAppearance updates Dorothy's read-only host appearance tokens and pushes
// `ui/notifications/host-context-changed` to every live, initialized `ui://`
// view whenever Theme, ThemePreference, FontSize, or FontFamily changed.
// It NEVER calls RefreshApp, NEVER rotates NavEpoch, and NEVER wakes the Agent.
func (h *MCPAppHost) SyncAppearance(next MCPAppHostAppearance) {
	norm := BuildMCPAppHostAppearance(next.ThemePreference, next.Dark, next.FontSize, next.FontFamily)
	if next.FontStack != "" {
		norm.FontStack = next.FontStack
	}

	h.mu.Lock()
	if h.appearanceSynced && h.appearance == norm {
		h.mu.Unlock()
		return
	}
	h.appearance = norm
	h.appearanceSynced = true
	targets := h.activeInitializedExtSessionsLocked()
	h.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	patch := MCPExtAppHostContext{
		Theme:           norm.Theme,
		ThemePreference: norm.ThemePreference,
		FontSize:        norm.FontSize,
		FontFamily:      norm.FontFamily,
		Styles:          BuildMCPExtAppHostStyles(norm),
	}
	for _, t := range targets {
		h.pushHostContextChanged(t.viewID, t.navEpoch, t.origin, patch)
	}
}

// SessionHandleForView builds a host-side session handle from SidebarManager's
// live ViewBinding for viewID. The handle stays strictly in the host process.
func (h *MCPAppHost) SessionHandleForView(viewID string) (MCPExtAppSessionHandle, bool) {
	if h.sidebar == nil {
		return MCPExtAppSessionHandle{}, false
	}
	b, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || b.Revoked {
		return MCPExtAppSessionHandle{}, false
	}
	return MCPExtAppSessionHandle{
		ViewID:       b.ViewID,
		NavEpoch:     b.NavEpoch,
		Origin:       b.Origin,
		ChannelToken: b.ChannelToken,
	}, true
}

// SessionHandleForApp builds a host-side session handle for an open appID.
func (h *MCPAppHost) SessionHandleForApp(appID string) (MCPExtAppSessionHandle, bool) {
	if h.sidebar == nil {
		return MCPExtAppSessionHandle{}, false
	}
	b, ok := h.sidebar.BindingFor(appID)
	if !ok || b.Revoked {
		return MCPExtAppSessionHandle{}, false
	}
	return MCPExtAppSessionHandle{
		ViewID:       b.ViewID,
		NavEpoch:     b.NavEpoch,
		Origin:       b.Origin,
		ChannelToken: b.ChannelToken,
	}, true
}

// ExtAppSession returns a read-only snapshot of viewID's ext-apps handshake state.
func (h *MCPAppHost) ExtAppSession(viewID string) (MCPExtAppSessionState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.extSessions[strings.TrimSpace(viewID)]
	if !ok || sess == nil {
		return MCPExtAppSessionState{}, false
	}
	return sess.snapshot(), true
}

// ExtAppAuditLog returns a copy of recent ext-apps protocol audit entries.
func (h *MCPAppHost) ExtAppAuditLog() []MCPExtAppAuditEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]MCPExtAppAuditEntry, len(h.extAuditLog))
	copy(out, h.extAuditLog)
	return out
}

func (h *MCPAppHost) currentLayoutMode() DorothyLayoutMode {
	if h.sidebar != nil && !h.sidebar.WideLayoutMode() {
		return DorothyLayoutNarrowOverlay
	}
	return DorothyLayoutSidePanel
}

func (h *MCPAppHost) buildHostContext(rec MCPAppViewRecord, app MCPAppHostAppearance) MCPExtAppHostContext {
	singlePanel := true
	layoutMode := h.currentLayoutMode()
	ctx := MCPExtAppHostContext{
		Theme:                 app.Theme,
		ThemePreference:       app.ThemePreference,
		FontSize:              app.FontSize,
		FontFamily:            app.FontFamily,
		DisplayMode:           MCPExtDisplayModeInline,
		AvailableDisplayModes: []MCPExtDisplayMode{MCPExtDisplayModeInline},
		LayoutMode:            layoutMode,
		SingleActivePanel:     &singlePanel,
		Platform:              "desktop",
		ContainerDimensions: &MCPExtAppContainerDimensions{
			MaxWidth:  sidePaneDefaultWidth,
			MaxHeight: defaultHeight,
		},
		Styles: BuildMCPExtAppHostStyles(app),
	}
	if toolName := h.resolveToolDisplayName(rec.Connection, rec.Operation); toolName != "" {
		ctx.ToolInfo = &MCPExtAppToolInfo{
			Tool: MCPExtAppToolSummary{Name: toolName},
		}
	}
	return ctx
}

func (h *MCPAppHost) resolveToolDisplayName(connName, opName string) string {
	if connName == "" || opName == "" {
		return ""
	}
	if h.caps != nil {
		if _, opSpec, _, found := h.caps.OperationSpec(connName, opName); found {
			if tn := strings.TrimSpace(opSpec.ToolName); tn != "" {
				return tn
			}
			return opSpec.Name
		}
	}
	return opName
}

// HandleExtAppMessage validates a host-bound MCPExtAppSessionHandle and
// dispatches one standard @modelcontextprotocol/ext-apps JSON-RPC 2.0 message
// from an unmodified `ui://` page.
//
// Returns (responseJSON, nil) for requests, or (nil, nil) for valid JSON-RPC
// notifications that require no reply.
func (h *MCPAppHost) HandleExtAppMessage(ctx context.Context, handle MCPExtAppSessionHandle, rawJSON []byte) ([]byte, error) {
	if len(rawJSON) > maxMCPAppPayloadBytes {
		h.recordExtAudit(handle.ViewID, handle.NavEpoch, handle.Origin, "", "", false, "payload_too_large", "message exceeds 64 KiB limit")
		return marshalExtJSONRPCError(nil, mcpExtErrPayloadTooLarge, fmt.Sprintf("mcp ext-apps message exceeds %d byte limit", maxMCPAppPayloadBytes), nil), nil
	}

	var msg MCPExtAppJSONRPCMessage
	if err := json.Unmarshal(rawJSON, &msg); err != nil {
		h.recordExtAudit(handle.ViewID, handle.NavEpoch, handle.Origin, "", "", false, "parse_error", err.Error())
		return marshalExtJSONRPCError(nil, mcpExtErrParseError, fmt.Sprintf("invalid JSON-RPC payload: %v", err), nil), nil
	}
	if strings.TrimSpace(msg.JSONRPC) != MCPExtAppsJSONRPCVersion || strings.TrimSpace(msg.Method) == "" {
		h.recordExtAudit(handle.ViewID, handle.NavEpoch, handle.Origin, msg.Method, "", false, "invalid_request", "jsonrpc 2.0 and method are required")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidRequest, "invalid JSON-RPC 2.0 message: jsonrpc='2.0' and non-empty method are required", nil), nil
	}

	isNotification := len(bytesTrimSpace(msg.ID)) == 0
	method := strings.TrimSpace(msg.Method)

	// Host-side V2-07 authentication: verify ViewID, NavEpoch, Origin, and
	// constant-time ChannelToken against SidebarManager's live ViewBinding.
	binding, rec, authCode, authErr := h.authenticateExtHandle(handle)
	if authErr != nil {
		h.recordExtAudit(handle.ViewID, handle.NavEpoch, handle.Origin, method, "", false, authCode, authErr.Error())
		if isNotification {
			return nil, authErr
		}
		return marshalExtJSONRPCError(msg.ID, mcpExtErrChannelRevoked, authErr.Error(), map[string]any{"code": authCode}), nil
	}

	switch method {
	case MCPExtMethodUIInitialize:
		if isNotification {
			h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, method, "", false, "invalid_request", "ui/initialize must include JSON-RPC id")
			return nil, errors.New("ui/initialize requires a JSON-RPC request id")
		}
		return h.handleExtInitialize(binding, rec, msg), nil

	case MCPExtMethodUIInitialized:
		return h.handleExtInitializedNotification(binding, rec, msg)

	case MCPExtMethodUIRequestDisplayMode:
		if isNotification {
			h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, method, "", false, "invalid_request", "ui/request-display-mode must include JSON-RPC id")
			return nil, errors.New("ui/request-display-mode requires a JSON-RPC request id")
		}
		return h.handleExtRequestDisplayMode(binding, rec, msg), nil

	case MCPExtMethodUISizeChanged:
		return h.handleExtSizeChanged(binding, msg)

	case MCPExtMethodToolsCall:
		if isNotification {
			h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, method, "", false, "invalid_request", "tools/call must include JSON-RPC id")
			return nil, errors.New("tools/call requires a JSON-RPC request id")
		}
		return h.handleExtToolsCall(ctx, handle, binding, rec, msg), nil

	default:
		// Fail closed on all unsupported/privileged methods (open-link, download-file,
		// message, update-model-context, filesystem, IPC, shell, memory, queue writes).
		reason := fmt.Sprintf("method %q is not supported or is forbidden by Dorothy MCP Apps host", method)
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, method, "", false, "method_not_supported", reason)
		if isNotification {
			return nil, fmt.Errorf("%w: %s", ErrViewPrivilegedForbidden, reason)
		}
		return marshalExtJSONRPCError(msg.ID, mcpExtErrMethodNotFound, reason, map[string]any{
			"code": "method_not_supported",
		}), nil
	}
}

func (h *MCPAppHost) authenticateExtHandle(handle MCPExtAppSessionHandle) (ViewBinding, MCPAppViewRecord, string, error) {
	if h.sidebar == nil {
		return ViewBinding{}, MCPAppViewRecord{}, "sidebar_unavailable", errors.New("sidebar manager is not configured")
	}
	vid := strings.TrimSpace(handle.ViewID)
	if vid == "" {
		return ViewBinding{}, MCPAppViewRecord{}, "channel_revoked", ErrViewChannelRevoked
	}
	binding, ok := h.sidebar.BindingForViewID(vid)
	if !ok || binding.Revoked {
		return ViewBinding{}, MCPAppViewRecord{}, "channel_revoked", ErrViewChannelRevoked
	}
	if handle.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(handle.ChannelToken, binding.ChannelToken) {
		return ViewBinding{}, MCPAppViewRecord{}, "stale_channel_token", ErrViewChannelRevoked
	}
	normOrigin, validOrigin := NormalizeOrigin(handle.Origin)
	if !validOrigin || normOrigin != binding.Origin || binding.Trust == AppTrustSystem || strings.HasPrefix(normOrigin, "dorothy-app://") {
		return ViewBinding{}, MCPAppViewRecord{}, "origin_mismatch", ErrViewOriginMismatch
	}

	h.mu.Lock()
	recPtr, exists := h.viewsByID[vid]
	var rec MCPAppViewRecord
	if exists && recPtr != nil {
		rec = recPtr.clone()
	}
	h.mu.Unlock()

	if !exists || rec.Closed {
		return ViewBinding{}, MCPAppViewRecord{}, "view_closed", ErrViewChannelRevoked
	}
	if rec.Mode != PresentationMCPApp || rec.FallbackActive {
		return ViewBinding{}, MCPAppViewRecord{}, "view_not_mcp_app", fmt.Errorf("%w: view %s is not an active standard MCP App", ErrViewActionForbidden, vid)
	}
	if rec.SandboxOrigin != "" && rec.SandboxOrigin != normOrigin {
		return ViewBinding{}, MCPAppViewRecord{}, "origin_mismatch", ErrViewOriginMismatch
	}
	return binding, rec, "", nil
}

func (h *MCPAppHost) handleExtInitialize(binding ViewBinding, rec MCPAppViewRecord, msg MCPExtAppJSONRPCMessage) []byte {
	var params MCPExtAppInitializeParams
	if len(msg.Params) > 0 {
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialize, "", false, "invalid_params", err.Error())
			return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, fmt.Sprintf("invalid ui/initialize params: %v", err), nil)
		}
	}
	reqVer := strings.TrimSpace(params.ProtocolVersion)
	if reqVer == "" {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialize, "", false, "missing_protocol_version", "protocolVersion is required")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, "protocolVersion is required in ui/initialize", map[string]any{
			"supportedProtocolVersions": []string{MCPExtAppsProtocolVersion},
		})
	}
	if reqVer != MCPExtAppsProtocolVersion {
		reason := fmt.Sprintf("unsupported MCP Apps protocolVersion %q (supported: %q)", reqVer, MCPExtAppsProtocolVersion)
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialize, reqVer, false, "unsupported_protocol_version", reason)
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, reason, map[string]any{
			"supportedProtocolVersions": []string{MCPExtAppsProtocolVersion},
		})
	}

	// Negotiate displayMode: Dorothy supports ONLY "inline" (side panel / narrow overlay).
	// If the guest declared only out-of-bounds modes (e.g. fullscreen/pip), record
	// fallback and enforce "inline".
	fallbackMode := false
	if len(params.AppCapabilities.AvailableDisplayModes) > 0 {
		supportsInline := false
		for _, m := range params.AppCapabilities.AvailableDisplayModes {
			if strings.EqualFold(strings.TrimSpace(m), string(MCPExtDisplayModeInline)) {
				supportsInline = true
				break
			}
		}
		if !supportsInline {
			fallbackMode = true
		}
	}

	layoutMode := h.currentLayoutMode()
	h.mu.Lock()
	app := h.appearance
	if app.FontSize <= 0 {
		app = defaultMCPAppHostAppearance()
		h.appearance = app
	}
	if h.extSessions == nil {
		h.extSessions = make(map[string]*mcpExtAppSession)
	}
	sess := &mcpExtAppSession{
		viewID:              binding.ViewID,
		appID:               rec.AppID,
		navEpoch:            binding.NavEpoch,
		origin:              binding.Origin,
		protocolVersion:     MCPExtAppsProtocolVersion,
		guestAppInfo:        params.AppInfo,
		handshakeCompleted:  true,
		initialized:         false,
		displayMode:         MCPExtDisplayModeInline,
		layoutMode:          layoutMode,
		fallbackDisplayMode: fallbackMode,
	}
	h.extSessions[binding.ViewID] = sess
	h.mu.Unlock()

	hostCaps := MCPExtAppHostCapabilities{}
	if !rec.FromHistory && !rec.FallbackActive && len(rec.AllowedTools) > 0 {
		hostCaps.ServerTools = &MCPExtAppServerToolsCapability{ListChanged: false}
	}

	res := MCPExtAppInitializeResult{
		ProtocolVersion: MCPExtAppsProtocolVersion,
		HostInfo: MCPExtAppImplementation{
			Name:    MCPExtAppsHostName,
			Version: MCPExtAppsHostVersion,
		},
		HostCapabilities: hostCaps,
		HostContext:      h.buildHostContext(rec, app),
	}

	code := "ok"
	reason := "handshake completed"
	if fallbackMode {
		code = "ok_display_mode_fallback"
		reason = "guest declared no inline displayMode; enforced inline fallback"
	}
	h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialize, params.AppInfo.Name, true, code, reason)
	return marshalExtJSONRPCResult(msg.ID, res)
}

func (h *MCPAppHost) handleExtInitializedNotification(binding ViewBinding, rec MCPAppViewRecord, _ MCPExtAppJSONRPCMessage) ([]byte, error) {
	h.mu.Lock()
	sess, ok := h.extSessions[binding.ViewID]
	if !ok || sess == nil || !sess.handshakeCompleted || sess.navEpoch != binding.NavEpoch || sess.origin != binding.Origin {
		h.mu.Unlock()
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialized, "", false, "not_initialized", "ui/initialize must complete before ui/notifications/initialized")
		return nil, errors.New("view session has not completed ui/initialize")
	}
	alreadyPushed := sess.initialResultPushed
	sess.initialized = true
	if !alreadyPushed {
		sess.initialResultPushed = true
	}
	h.mu.Unlock()

	h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIInitialized, rec.AppID, true, "ok", "initialized")

	// Deliver initial tool input & stored tool result once per epoch without ever
	// re-executing the underlying operation (V2-06).
	if !alreadyPushed {
		if len(rec.InitialInput) > 0 {
			h.deliverExtNotification(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolInput, map[string]any{
				"arguments": rec.InitialInput,
			})
		}
		if rec.LastResult != nil {
			h.pushToolResultToSession(binding.ViewID, binding.NavEpoch, binding.Origin, *rec.LastResult)
		}
	}
	return nil, nil
}

func (h *MCPAppHost) handleExtRequestDisplayMode(binding ViewBinding, _ MCPAppViewRecord, msg MCPExtAppJSONRPCMessage) []byte {
	if !h.hasCompletedHandshake(binding) {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIRequestDisplayMode, "", false, "not_initialized", "ui/initialize required before requesting displayMode")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrForbidden, "view session must complete ui/initialize before requesting displayMode", map[string]any{"code": "not_initialized"})
	}

	var req MCPExtDisplayModeRequest
	if len(msg.Params) == 0 || json.Unmarshal(msg.Params, &req) != nil {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIRequestDisplayMode, "", false, "invalid_params", "mode parameter is required")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, "ui/request-display-mode requires a JSON object with a non-empty mode", nil)
	}
	reqMode := strings.ToLower(strings.TrimSpace(req.Mode))
	if reqMode == "" {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIRequestDisplayMode, "", false, "invalid_params", "empty display mode")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, "display mode must not be empty", nil)
	}

	layoutMode := h.currentLayoutMode()
	if reqMode == string(MCPExtDisplayModeInline) {
		h.mu.Lock()
		if sess, ok := h.extSessions[binding.ViewID]; ok && sess != nil && sess.navEpoch == binding.NavEpoch {
			sess.displayMode = MCPExtDisplayModeInline
			sess.layoutMode = layoutMode
		}
		h.mu.Unlock()
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIRequestDisplayMode, reqMode, true, "ok", string(layoutMode))
		return marshalExtJSONRPCResult(msg.ID, MCPExtDisplayModeResult{
			Mode:              MCPExtDisplayModeInline,
			Accepted:          true,
			RequestedMode:     reqMode,
			LayoutMode:        layoutMode,
			SingleActivePanel: true,
		})
	}

	// Explicitly reject out-of-bounds modes (fullscreen, pip, popup, window,
	// standalone, modal, detached, or unknown) and fall back cleanly to "inline"
	// mapped to Dorothy's single active right panel / narrow overlay (apps.md §3).
	reason := fmt.Sprintf("display mode %q is rejected by Dorothy (single active side panel / narrow overlay only); falling back to %q", reqMode, MCPExtDisplayModeInline)
	h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUIRequestDisplayMode, reqMode, false, "display_mode_rejected_fallback", reason)
	return marshalExtJSONRPCResult(msg.ID, MCPExtDisplayModeResult{
		Mode:              MCPExtDisplayModeInline,
		Accepted:          false,
		Rejected:          true,
		RequestedMode:     reqMode,
		FallbackMode:      MCPExtDisplayModeInline,
		Reason:            reason,
		LayoutMode:        layoutMode,
		SingleActivePanel: true,
	})
}

func (h *MCPAppHost) handleExtSizeChanged(binding ViewBinding, msg MCPExtAppJSONRPCMessage) ([]byte, error) {
	if !h.hasCompletedHandshake(binding) {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUISizeChanged, "", false, "not_initialized", "ui/initialize required")
		return nil, errors.New("view session has not completed ui/initialize")
	}
	// Accept standard ResizeObserver size-changed notifications cleanly without
	// allowing the guest to resize or break out of Dorothy's host container.
	h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodUISizeChanged, "", true, "ok", "accepted_bounded")
	return nil, nil
}

func (h *MCPAppHost) handleExtToolsCall(
	ctx context.Context,
	handle MCPExtAppSessionHandle,
	binding ViewBinding,
	rec MCPAppViewRecord,
	msg MCPExtAppJSONRPCMessage,
) []byte {
	if !h.hasCompletedHandshake(binding) {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, "", false, "not_initialized", "ui/initialize required before tools/call")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrForbidden, "view session must complete ui/initialize before calling tools/call", map[string]any{"code": "not_initialized"})
	}

	var params MCPExtAppToolCallParams
	if len(msg.Params) == 0 || json.Unmarshal(msg.Params, &params) != nil {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, "", false, "invalid_params", "invalid tools/call params")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, "tools/call requires a JSON object with tool name", nil)
	}
	rawToolName := strings.TrimSpace(params.Name)
	if rawToolName == "" {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, "", false, "invalid_params", "tool name is required")
		return marshalExtJSONRPCError(msg.ID, mcpExtErrInvalidParams, "tools/call params.name is required", nil)
	}

	connName, opName, opSpec, resolved := h.resolveExtToolTarget(rec, rawToolName)
	if !resolved {
		reason := fmt.Sprintf("tool %q is not granted or not registered for view %s", rawToolName, binding.ViewID)
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, rawToolName, false, "tool_not_granted", reason)
		return marshalExtJSONRPCError(msg.ID, mcpExtErrForbidden, reason, map[string]any{"code": "tool_not_granted"})
	}

	targetAddr := connName + "/" + opName
	objRef, objErr := resolveExtToolObjectRef(params, opSpec, rec)
	if objErr != nil {
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, targetAddr, false, "object_forbidden", objErr.Error())
		return marshalExtJSONRPCError(msg.ID, mcpExtErrForbidden, objErr.Error(), map[string]any{"code": "object_forbidden"})
	}
	expectedRev := extractExtMetaString(params.Meta, "expectedRevision", "expected_revision")
	stdReqID := extractExtMetaString(params.Meta, "standardRequestId", "standard_request_id")

	// Strictly route through HandleMCPAppToolCall -> CoreViewGrant ->
	// CapabilityActionInvoker -> P2-03/P2-13 authorization chain.
	res, _, err := h.HandleMCPAppToolCall(ctx, MCPAppToolCallRequest{
		ViewID:            handle.ViewID,
		NavEpoch:          handle.NavEpoch,
		Origin:            handle.Origin,
		ChannelToken:      handle.ChannelToken,
		Connection:        connName,
		Operation:         opName,
		Input:             params.Arguments,
		ObjectRef:         objRef,
		ExpectedRevision:  expectedRev,
		StandardRequestID: stdReqID,
	})
	if err != nil {
		rpcCode, auditCode := classifyExtToolCallError(err)
		h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, targetAddr, false, auditCode, err.Error())
		return marshalExtJSONRPCError(msg.ID, rpcCode, err.Error(), map[string]any{"code": auditCode})
	}

	h.recordExtAudit(binding.ViewID, binding.NavEpoch, binding.Origin, MCPExtMethodToolsCall, targetAddr, true, "ok", res.Summary)
	return marshalExtJSONRPCResult(msg.ID, buildMCPExtCallToolResult(res))
}

func (h *MCPAppHost) resolveExtToolTarget(rec MCPAppViewRecord, rawName string) (connName, opName string, opSpec model.CapabilityOperationSpec, ok bool) {
	trimmed := strings.TrimSpace(rawName)
	if trimmed == "" {
		return "", "", model.CapabilityOperationSpec{}, false
	}

	candidateConn := rec.Connection
	candidateOp := trimmed
	if c, o, hasSlash := strings.Cut(trimmed, "/"); hasSlash {
		candidateConn = strings.ToLower(strings.TrimSpace(c))
		candidateOp = strings.TrimSpace(o)
		if candidateConn == "" || candidateOp == "" {
			return "", "", model.CapabilityOperationSpec{}, false
		}
	}

	if h.caps != nil {
		// Exact operation name match first.
		normOp := strings.ToLower(candidateOp)
		if _, spec, _, found := h.caps.OperationSpec(candidateConn, normOp); found {
			return candidateConn, spec.Name, spec, true
		}
		// Standard MCP server ToolName match (e.g. "get_pr" -> operation "get-pr").
		cfg, _, _, _ := h.caps.OperationSpec(candidateConn, "")
		for _, op := range cfg.Operations {
			toolName := strings.TrimSpace(op.ToolName)
			if toolName != "" && (toolName == candidateOp || strings.EqualFold(toolName, candidateOp)) {
				return candidateConn, op.Name, op, true
			}
			if strings.EqualFold(op.Name, candidateOp) {
				return candidateConn, op.Name, op, true
			}
		}
		return "", "", model.CapabilityOperationSpec{}, false
	}

	// Without capability manager (unit-test fallback), accept only explicit allowed tools.
	normOp := strings.ToLower(candidateOp)
	if rec.AllowedTools[candidateConn+"/"+normOp] {
		return candidateConn, normOp, model.CapabilityOperationSpec{Name: normOp}, true
	}
	return "", "", model.CapabilityOperationSpec{}, false
}

func resolveExtToolObjectRef(params MCPExtAppToolCallParams, opSpec model.CapabilityOperationSpec, rec MCPAppViewRecord) (string, error) {
	explicit := extractExtMetaString(params.Meta, "objectRef", "object_ref")
	argObj := ""
	if field := strings.TrimSpace(opSpec.ObjectRefField); field != "" && len(params.Arguments) > 0 {
		if raw, exists := params.Arguments[field]; exists && raw != nil {
			argObj = scalarToString(raw)
		}
	}
	// Never allow guest-supplied _meta.objectRef to override a conflicting
	// authoritative ObjectRefField argument.
	if explicit != "" && argObj != "" && explicit != argObj {
		return "", fmt.Errorf("%w: _meta.objectRef %q conflicts with argument %s=%q", ErrViewObjectForbidden, explicit, opSpec.ObjectRefField, argObj)
	}
	if argObj != "" {
		return argObj, nil
	}
	if explicit != "" {
		return explicit, nil
	}
	// Only infer a single bound object when the operation has no ObjectRefField
	// (so an operation carrying a wrong or omitted object argument still fails closed).
	if strings.TrimSpace(opSpec.ObjectRefField) == "" && len(rec.GrantedObjects) == 1 {
		for obj := range rec.GrantedObjects {
			return obj, nil
		}
	}
	return "", nil
}

func extractExtMetaString(meta map[string]any, keys ...string) string {
	if len(meta) == 0 {
		return ""
	}
	for _, k := range keys {
		if raw, ok := meta[k]; ok && raw != nil {
			if s := strings.TrimSpace(scalarToString(raw)); s != "" {
				return s
			}
		}
	}
	return ""
}

func scalarToString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return strings.TrimSpace(x.String())
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}

func classifyExtToolCallError(err error) (int, string) {
	switch {
	case errors.Is(err, ErrViewChannelRevoked):
		return mcpExtErrChannelRevoked, "channel_revoked"
	case errors.Is(err, ErrViewOriginMismatch):
		return mcpExtErrChannelRevoked, "origin_mismatch"
	case errors.Is(err, ErrViewReadOnly):
		return mcpExtErrForbidden, "view_read_only"
	case errors.Is(err, ErrViewObjectForbidden):
		return mcpExtErrForbidden, "object_forbidden"
	case errors.Is(err, ErrViewActionForbidden), errors.Is(err, ErrViewPrivilegedForbidden):
		return mcpExtErrForbidden, "tool_forbidden"
	default:
		return mcpExtErrForbidden, "tool_call_denied"
	}
}

func buildMCPExtCallToolResult(res model.CapabilityInvokeResult) MCPExtAppCallToolResult {
	var structured map[string]any
	if len(res.Structured) > 0 {
		if raw, err := json.Marshal(res.Structured); err == nil {
			_ = json.Unmarshal(raw, &structured)
		}
	}
	text := strings.TrimSpace(res.Content)
	if text == "" && len(structured) > 0 {
		if raw, err := json.Marshal(structured); err == nil {
			text = string(raw)
		}
	}
	if text == "" {
		text = strings.TrimSpace(res.Summary)
	}
	var content []MCPExtAppContentBlock
	if text != "" {
		content = []MCPExtAppContentBlock{{Type: "text", Text: text}}
	} else {
		content = []MCPExtAppContentBlock{}
	}
	isErr := res.State == model.CapabilityStateFailed || res.State == model.CapabilityStateUnknown
	return MCPExtAppCallToolResult{
		Content:           content,
		StructuredContent: structured,
		IsError:           isErr,
	}
}

// PumpExtAppView drains queued standard JSON-RPC 2.0 messages from a mounted
// `ui://` view's `window.__dorothyMCPOutbox` (populated by the minimal
// PostMessageTransport shim), binds them strictly on the host side to the view's
// live (ViewID, NavEpoch, Origin, ChannelToken), dispatches each through
// HandleExtAppMessage, and delivers JSON-RPC responses back via
// `window.__dorothyDeliverMCPMessage`.
func (h *MCPAppHost) PumpExtAppView(ctx context.Context, viewID string) (int, error) {
	handle, ok := h.SessionHandleForView(viewID)
	if !ok {
		return 0, ErrViewChannelRevoked
	}
	if h.sidebar == nil {
		return 0, errors.New("sidebar manager is not configured")
	}
	const drainScript = `JSON.stringify(Array.isArray(window.__dorothyMCPOutbox)?window.__dorothyMCPOutbox.splice(0,32):[])`
	rawVal, err := h.sidebar.EvalView(handle.ViewID, handle.NavEpoch, handle.Origin, drainScript)
	if err != nil {
		return 0, err
	}
	rawStr, ok := rawVal.(string)
	if !ok || strings.TrimSpace(rawStr) == "" {
		return 0, nil
	}
	var batch []json.RawMessage
	if err := json.Unmarshal([]byte(rawStr), &batch); err != nil {
		return 0, fmt.Errorf("invalid mcp outbox batch: %w", err)
	}
	processed := 0
	for _, rawMsg := range batch {
		processed++
		respBytes, _ := h.HandleExtAppMessage(ctx, handle, rawMsg)
		if len(respBytes) == 0 {
			continue
		}
		safeResp := escapeInlineJSJSON(string(respBytes))
		deliverScript := fmt.Sprintf("window.__dorothyDeliverMCPMessage&&window.__dorothyDeliverMCPMessage(%s);", safeResp)
		_, _ = h.sidebar.EvalView(handle.ViewID, handle.NavEpoch, handle.Origin, deliverScript)
	}
	return processed, nil
}

// PushExtAppToolResult pushes a standard `ui/notifications/tool-result` JSON-RPC
// notification to viewID if it has an active, initialized ext-apps session on
// its current live epoch.
func (h *MCPAppHost) PushExtAppToolResult(viewID string, res model.CapabilityInvokeResult) bool {
	if h.sidebar == nil {
		return false
	}
	b, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || b.Revoked {
		return false
	}
	h.mu.Lock()
	sess, hasSess := h.extSessions[viewID]
	valid := hasSess && sess != nil && sess.initialized && sess.navEpoch == b.NavEpoch && sess.origin == b.Origin
	h.mu.Unlock()
	if !valid {
		return false
	}
	return h.pushToolResultToSession(b.ViewID, b.NavEpoch, b.Origin, res)
}

func (h *MCPAppHost) pushToolResultToSession(viewID string, epoch uint64, origin string, res model.CapabilityInvokeResult) bool {
	payload := buildMCPExtCallToolResult(res)
	if !h.deliverExtNotification(viewID, epoch, origin, MCPExtMethodToolResult, payload) {
		return false
	}
	h.mu.Lock()
	if sess, ok := h.extSessions[viewID]; ok && sess != nil && sess.navEpoch == epoch {
		sess.toolResultsPushed++
	}
	h.mu.Unlock()
	return true
}

func (h *MCPAppHost) pushHostContextChanged(viewID string, epoch uint64, origin string, patch MCPExtAppHostContext) bool {
	if !h.deliverExtNotification(viewID, epoch, origin, MCPExtMethodHostContextChanged, patch) {
		return false
	}
	h.mu.Lock()
	if sess, ok := h.extSessions[viewID]; ok && sess != nil && sess.navEpoch == epoch {
		sess.contextUpdatesPushed++
		if patch.LayoutMode != "" {
			sess.layoutMode = patch.LayoutMode
		}
		if patch.DisplayMode != "" {
			sess.displayMode = patch.DisplayMode
		}
	}
	h.mu.Unlock()
	return true
}

func (h *MCPAppHost) deliverExtNotification(viewID string, expectedEpoch uint64, expectedOrigin string, method string, params any) bool {
	if h.sidebar == nil {
		return false
	}
	b, ok := h.sidebar.BindingForViewID(viewID)
	if !ok || b.Revoked || b.NavEpoch != expectedEpoch || b.Origin != expectedOrigin {
		return false
	}

	rawParams, err := json.Marshal(params)
	if err != nil {
		return false
	}
	notif := MCPExtAppJSONRPCMessage{
		JSONRPC: MCPExtAppsJSONRPCVersion,
		Method:  method,
		Params:  rawParams,
	}
	rawMsg, err := json.Marshal(notif)
	if err != nil {
		return false
	}

	// Deliver to mounted WebView via safe JS invocation (no reload, no epoch bump).
	safeJS := escapeInlineJSJSON(string(rawMsg))
	script := fmt.Sprintf("window.__dorothyDeliverMCPMessage&&window.__dorothyDeliverMCPMessage(%s);", safeJS)
	if _, evalErr := h.sidebar.EvalView(viewID, expectedEpoch, expectedOrigin, script); evalErr != nil {
		return false
	}

	h.mu.Lock()
	listener := h.extOutbound
	h.mu.Unlock()

	if listener != nil {
		cp := make([]byte, len(rawMsg))
		copy(cp, rawMsg)
		listener(viewID, cp)
	}
	return true
}

type extSessionTarget struct {
	viewID   string
	navEpoch uint64
	origin   string
}

func (h *MCPAppHost) activeInitializedExtSessionsLocked() []extSessionTarget {
	if len(h.extSessions) == 0 {
		return nil
	}
	targets := make([]extSessionTarget, 0, len(h.extSessions))
	for vid, sess := range h.extSessions {
		if sess == nil || !sess.handshakeCompleted {
			continue
		}
		rec, exists := h.viewsByID[vid]
		if !exists || rec == nil || rec.Closed || rec.FallbackActive || rec.Mode != PresentationMCPApp {
			continue
		}
		targets = append(targets, extSessionTarget{
			viewID:   vid,
			navEpoch: sess.navEpoch,
			origin:   sess.origin,
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].viewID < targets[j].viewID })
	return targets
}

func (h *MCPAppHost) broadcastLayoutContextChanged() {
	layoutMode := h.currentLayoutMode()
	h.mu.Lock()
	targets := h.activeInitializedExtSessionsLocked()
	h.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	singlePanel := true
	patch := MCPExtAppHostContext{
		DisplayMode:           MCPExtDisplayModeInline,
		AvailableDisplayModes: []MCPExtDisplayMode{MCPExtDisplayModeInline},
		LayoutMode:            layoutMode,
		SingleActivePanel:     &singlePanel,
		ContainerDimensions: &MCPExtAppContainerDimensions{
			MaxWidth:  sidePaneDefaultWidth,
			MaxHeight: defaultHeight,
		},
	}
	for _, t := range targets {
		h.pushHostContextChanged(t.viewID, t.navEpoch, t.origin, patch)
	}
}

func (h *MCPAppHost) onExtAppLifecycle(event, viewID string) {
	switch event {
	case "refresh", "navigate", "origin_changed", "crash", "close":
		vid := strings.TrimSpace(viewID)
		if vid == "" {
			return
		}
		h.mu.Lock()
		delete(h.extSessions, vid)
		h.mu.Unlock()
	case "layout_changed":
		h.broadcastLayoutContextChanged()
	}
}

func (h *MCPAppHost) hasCompletedHandshake(binding ViewBinding) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.extSessions[binding.ViewID]
	return ok && sess != nil && sess.handshakeCompleted && sess.navEpoch == binding.NavEpoch && sess.origin == binding.Origin
}

func (h *MCPAppHost) recordExtAudit(viewID string, epoch uint64, origin, method, target string, allowed bool, code, reason string) {
	entry := MCPExtAppAuditEntry{
		Timestamp: h.now(),
		ViewID:    strings.TrimSpace(viewID),
		NavEpoch:  epoch,
		Origin:    strings.TrimSpace(origin),
		Method:    strings.TrimSpace(method),
		Target:    strings.TrimSpace(target),
		Allowed:   allowed,
		Code:      strings.TrimSpace(code),
		Reason:    strings.TrimSpace(reason),
	}
	h.mu.Lock()
	if len(h.extAuditLog) >= maxMCPExtAuditEntries {
		h.extAuditLog = append(h.extAuditLog[1:], entry)
	} else {
		h.extAuditLog = append(h.extAuditLog, entry)
	}
	h.mu.Unlock()
}

func marshalExtJSONRPCResult(id json.RawMessage, result any) []byte {
	resp := MCPExtAppJSONRPCMessage{
		JSONRPC: MCPExtAppsJSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Result:  result,
	}
	out, _ := json.Marshal(resp)
	return out
}

func marshalExtJSONRPCError(id json.RawMessage, code int, message string, data any) []byte {
	resp := MCPExtAppJSONRPCMessage{
		JSONRPC: MCPExtAppsJSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Error: &MCPExtAppJSONRPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
	out, _ := json.Marshal(resp)
	return out
}

func normalizeJSONRPCID(id json.RawMessage) json.RawMessage {
	trimmed := bytesTrimSpace(id)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	return trimmed
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
