package ui

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/png"
	"log"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

// Sentinel errors returned by the managed desktop WebView container and its
// scoped view-channel dispatcher (V2-07, V2-14, V2-44).
var (
	ErrWebViewUnavailable      = errors.New("webview backend unavailable")
	ErrViewNotFound            = errors.New("view instance not found")
	ErrViewChannelRevoked      = errors.New("view channel revoked or stale")
	ErrViewOriginMismatch      = errors.New("view origin mismatch")
	ErrViewActionForbidden     = errors.New("view action forbidden for this view")
	ErrViewPrivilegedForbidden = errors.New("privileged host action forbidden from webview")
	ErrViewObjectForbidden     = errors.New("view does not have permission for requested object")
	ErrViewReadOnly            = errors.New("view is read-only")
	ErrSelectionExpired        = errors.New("view selection reference expired")
	ErrUntrustedSystemClaim    = errors.New("external app cannot claim system trust or system origin")
)

// AppTrustLevel separates built-in Dorothy system pages from external pages
// sharing the same side container (apps.md §1, V2-44). System trust is assigned
// exclusively by Dorothy's built-in catalog, never by page titles or URLs.
type AppTrustLevel string

const (
	AppTrustSystem   AppTrustLevel = "system"
	AppTrustExternal AppTrustLevel = "external"
)

// ViewStatus tracks the host-managed lifecycle state of a side App container.
type ViewStatus string

const (
	ViewStatusIdle     ViewStatus = "idle"
	ViewStatusMounting ViewStatus = "mounting"
	ViewStatusReady    ViewStatus = "ready"
	ViewStatusDegraded ViewStatus = "degraded"
	ViewStatusClosed   ViewStatus = "closed"
)

// ViewAction enumerates managed actions a side App view may request through the
// host channel. Privileged actions are declared explicitly so the dispatcher
// rejects them deterministically and records audit evidence (V2-07).
type ViewAction string

const (
	// Allowed (when explicitly granted per-view by the host):
	ViewActionReadSnapshot       ViewAction = "read_snapshot"
	ViewActionRefresh            ViewAction = "refresh"
	ViewActionSelectObject       ViewAction = "select_object"
	ViewActionAttachDraft        ViewAction = "attach_draft"
	ViewActionProposeConfigPatch ViewAction = "propose_config_patch"

	// Unconditionally forbidden from any WebView page (V2-07):
	ViewActionWriteMainQueue    ViewAction = "write_main_queue"
	ViewActionImpersonateMaster ViewAction = "impersonate_master"
	ViewActionReadCredentials   ViewAction = "read_credentials"
	ViewActionExecShell         ViewAction = "exec_shell"
	ViewActionUpgradePrivilege  ViewAction = "upgrade_privilege"
)

// IsPrivilegedForbiddenAction reports whether an action is permanently off-limits
// to every WebView page regardless of trust level (apps.md §5, V2-07).
func IsPrivilegedForbiddenAction(action ViewAction) bool {
	switch action {
	case ViewActionWriteMainQueue,
		ViewActionImpersonateMaster,
		ViewActionReadCredentials,
		ViewActionExecShell,
		ViewActionUpgradePrivilege:
		return true
	default:
		return false
	}
}

// isMutatingViewAction reports whether an action attempts to mutate state or
// escalate beyond passive viewing.
func isMutatingViewAction(action ViewAction) bool {
	switch action {
	case ViewActionProposeConfigPatch, ViewActionWriteMainQueue, ViewActionUpgradePrivilege:
		return true
	default:
		return false
	}
}

// WebViewCreateOptions configures a mounted WebView instance created by a
// WebViewBackend. Callbacks may fire asynchronously from platform threads.
type WebViewCreateOptions struct {
	ViewID          string
	AppID           string
	Origin          string
	URL             string
	HTML            string
	BaseURL         string
	Trust           AppTrustLevel
	BackgroundColor string
	ZoomFactor      float64

	OnWillNavigate      func(targetURL string) bool // return false to block navigation
	OnDidNavigate       func(currentURL string)
	OnDidFinishLoad     func()
	OnDidFailLoad       func(reason string)
	OnRenderProcessGone func(reason string)
	OnMessage           func(rawJSON string) (string, error)
}

// WebViewInstance abstracts a single mounted platform or simulated WebView.
// Implementations must be safe for concurrent use.
type WebViewInstance interface {
	NativeView() ui.NativeWebView
	URL() string
	LoadURL(rawURL string) error
	LoadHTML(markup, baseURL string) error
	Reload() error
	Eval(script string) (any, error)
	CapturePage() ([]byte, error)
	Focus()
	SetZoomFactor(factor float64)
	ZoomFactor() float64
	Destroy()
	IsDestroyed() bool
}

// WebViewBackend creates and manages WebView instances for the desktop shell.
// Production desktop windows use MyGoWebViewBackend; offscreen renders and
// degraded-mode tests use UnavailableWebViewBackend or FakeWebViewBackend.
type WebViewBackend interface {
	Name() string
	Available() bool
	UnavailableReason() string
	Create(opts WebViewCreateOptions) (WebViewInstance, error)
}

// NormalizeOrigin extracts a canonical "<scheme>://<host>[:<port>]" origin from
// a URL string. Schemes outside http, https, and dorothy-app (as well as URLs
// with userinfo, empty hosts, or opaque targets like about:blank, javascript:,
// data:, file:) return ("", false) so they never match a granted origin.
func NormalizeOrigin(rawURL string) (string, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "http", "https", "dorothy-app":
	default:
		return "", false
	}
	if u.User != nil {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", false
	}
	port := strings.TrimSpace(u.Port())
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") || scheme == "dorothy-app" {
		port = ""
	}
	if strings.Contains(host, ":") {
		// IPv6 literal
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, true
	}
	return scheme + "://" + host, true
}

func isSystemSchemeURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(u.Scheme), "dorothy-app")
}

func generateChannelToken() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func constantTimeTokenEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// ViewBinding is the host-issued capability binding for a mounted side App
// instance. Every refresh, origin change, or close increments NavEpoch and
// rotates or clears ChannelToken so stale requests fail deterministically (V2-07).
type ViewBinding struct {
	ViewID         string
	AppID          string
	Trust          AppTrustLevel
	Origin         string
	NavEpoch       uint64
	ChannelToken   string
	ReadOnly       bool
	Revoked        bool
	AllowedActions map[ViewAction]bool
	GrantedObjects map[string]bool
	IssuedAt       time.Time
}

// Clone returns a deep copy of the binding safe to inspect outside locks.
func (b ViewBinding) Clone() ViewBinding {
	out := b
	if len(b.AllowedActions) > 0 {
		out.AllowedActions = make(map[ViewAction]bool, len(b.AllowedActions))
		for k, v := range b.AllowedActions {
			out.AllowedActions[k] = v
		}
	}
	if len(b.GrantedObjects) > 0 {
		out.GrantedObjects = make(map[string]bool, len(b.GrantedObjects))
		for k, v := range b.GrantedObjects {
			out.GrantedObjects[k] = v
		}
	}
	return out
}

// ViewActionRequest is a scoped request submitted through a view's host channel.
type ViewActionRequest struct {
	ViewID       string
	NavEpoch     uint64
	Origin       string
	ChannelToken string
	Action       ViewAction
	ObjectID     string
	Payload      map[string]string
}

// ViewActionResult describes the host-validated outcome of a ViewActionRequest.
type ViewActionResult struct {
	Allowed         bool
	Action          ViewAction
	ViewID          string
	NavEpoch        uint64
	ChannelToken    string
	WokeAgent       bool
	Snapshot        *ViewSnapshotProjection
	DraftAttached   bool
	SelectedObject  string
	ProposedSummary string
}

// ViewAuditEntry records every allowed or rejected view-channel call for
// verification and diagnostics without leaking tokens or credentials.
type ViewAuditEntry struct {
	Timestamp time.Time
	ViewID    string
	AppID     string
	NavEpoch  uint64
	Origin    string
	Action    ViewAction
	ObjectID  string
	Allowed   bool
	Reason    string
}

// ViewSelectionRef binds a page selection or focused object to the exact view
// instance, navigation epoch, and origin from which it was captured (webview.md §2).
type ViewSelectionRef struct {
	ViewID      string
	AppID       string
	NavEpoch    uint64
	Origin      string
	ObjectID    string
	TextPreview string
	RangeLabel  string
	SourceLabel string
	Trust       AppTrustLevel
	CapturedAt  time.Time
}

// Validate checks whether the selection reference still matches an active,
// unrevoked ViewBinding at the same view instance, navigation epoch, and origin.
func (r ViewSelectionRef) Validate(binding ViewBinding) error {
	if binding.Revoked || binding.ViewID == "" {
		return ErrSelectionExpired
	}
	if r.ViewID == "" || r.ViewID != binding.ViewID {
		return ErrSelectionExpired
	}
	if r.NavEpoch == 0 || r.NavEpoch != binding.NavEpoch {
		return ErrSelectionExpired
	}
	if r.Origin == "" || r.Origin != binding.Origin {
		return ErrSelectionExpired
	}
	return nil
}

// FormatQuote returns a provenance-tagged excerpt suitable for attaching to
// the master's chat draft while keeping external/view content distinct from
// master instructions (apps.md §5, webview.md §2).
func (r ViewSelectionRef) FormatQuote() string {
	originTag := "系统视图"
	if r.Trust == AppTrustExternal {
		originTag = "外部页面"
	}
	header := fmt.Sprintf("[%s · %s", originTag, r.SourceLabel)
	if r.ObjectID != "" {
		header += " · " + r.ObjectID
	}
	if r.RangeLabel != "" {
		header += " · " + r.RangeLabel
	}
	header += "]"
	preview := strings.TrimSpace(r.TextPreview)
	if preview == "" {
		return header
	}
	return header + "\n> " + strings.ReplaceAll(preview, "\n", "\n> ")
}

// ViewSnapshotProjection is the sanitized read-only state exposed to built-in
// system sample pages. It strictly omits IPC addresses, bearer tokens, raw
// credentials, and internal session IDs (V2-07, V2-43).
type ViewSnapshotProjection struct {
	Theme          string               `json:"theme"`
	FontSize       int                  `json:"font_size"`
	FontFamily     string               `json:"font_family"`
	HarnessKind    model.HarnessKind    `json:"harness_kind"`
	Model          string               `json:"model"`
	AgentConnected bool                 `json:"agent_connected"`
	Busy           bool                 `json:"busy"`
	PendingQueue   int                  `json:"pending_queue"`
	ActiveReminder int                  `json:"active_reminders"`
	Tasks          []ViewTaskProjection `json:"tasks,omitempty"`
	CoreOffline    bool                 `json:"core_offline"`
	UpdatedAt      time.Time            `json:"updated_at"`
}

// ViewTaskProjection is a sanitized task card summary for the Board sample page.
type ViewTaskProjection struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// BuildSanitizedViewSnapshot builds a ViewSnapshotProjection from State fields
// without copying any IPC endpoints, tokens, or secrets.
func BuildSanitizedViewSnapshot(cfg model.AppConfig, status model.RuntimeStatus, reminders []model.Reminder, tasks []model.ManagedTask, coreOffline bool, now time.Time) ViewSnapshotProjection {
	activeRem := 0
	for _, r := range reminders {
		if r.Status == model.ReminderActive {
			activeRem++
		}
	}
	projTasks := make([]ViewTaskProjection, 0, len(tasks))
	for _, t := range tasks {
		projTasks = append(projTasks, ViewTaskProjection{
			ID:     t.ID,
			Title:  t.Title,
			Status: string(t.Status),
		})
	}
	if len(projTasks) == 0 {
		// Provide local P2-14 sample cards when Core has no live tasks yet so
		// the Board sample page can be verified standalone (Issue #16).
		projTasks = []ViewTaskProjection{
			{ID: "task:sample-101", Title: "整理早晨日程与待办", Status: "running"},
			{ID: "task:sample-102", Title: "核对周报数据与摘要", Status: "queued"},
		}
	}
	return ViewSnapshotProjection{
		Theme:          cfg.Theme,
		FontSize:       model.ClampFontSize(cfg.FontSize),
		FontFamily:     chatFontLabel(cfg.FontFamily),
		HarnessKind:    cfg.Harness.Kind,
		Model:          status.Model,
		AgentConnected: status.AgentConnected,
		Busy:           status.Busy,
		PendingQueue:   status.PendingQueue,
		ActiveReminder: activeRem,
		Tasks:          projTasks,
		CoreOffline:    coreOffline,
		UpdatedAt:      now,
	}
}

// --- Real mygo desktop WebView backend ---

// MyGoWebViewBackend bridges Dorothy's WebView container abstraction onto
// mygo.Window.NewWebView and mygo.WebViewAvailable().
type MyGoWebViewBackend struct {
	win              *mygo.Window
	forceUnavailable bool
	overrideReason   string
}

// dorothyAppProtocolOnce registers the built-in "dorothy-app" scheme with mygo
// before any window or WebView is created. On Windows WebView2, mygo only maps
// LoadHTML(..., "dorothy-app://<host>/") onto http://<host>.dorothy-app.localhost/
// and intercepts WebResourceRequested when the scheme is registered in
// mygo.Protocol; without this registration, WebView2 rejects navigation to
// unregistered custom schemes and leaves built-in system views blank.
// Any direct non-LoadHTML request fails closed with 404 Not Found.
var dorothyAppProtocolOnce sync.Once

func registerDorothyAppProtocol() {
	dorothyAppProtocolOnce.Do(func() {
		if err := mygo.Protocol.HandleFunc("dorothy-app", http.NotFound); err != nil {
			log.Printf("ui: register dorothy-app protocol failed: %v", err)
		}
	})
}

// NewMyGoWebViewBackend constructs the desktop WebView backend bound to win.
// Setting forceUnavailable (or env DOROTHY_DISABLE_WEBVIEW=1) forces graceful
// native degradation even on hosts that have a system WebView runtime (V2-44).
func NewMyGoWebViewBackend(win *mygo.Window, forceUnavailable bool) *MyGoWebViewBackend {
	registerDorothyAppProtocol()
	envDisabled := strings.TrimSpace(os.Getenv("DOROTHY_DISABLE_WEBVIEW"))
	disabled := forceUnavailable || envDisabled == "1" || strings.EqualFold(envDisabled, "true")
	reason := ""
	if disabled {
		reason = "WebView 已通过运行时开关禁用（降级验证模式）"
	}
	return &MyGoWebViewBackend{
		win:              win,
		forceUnavailable: disabled,
		overrideReason:   reason,
	}
}

func (b *MyGoWebViewBackend) Name() string { return "mygo-native" }

func (b *MyGoWebViewBackend) Available() bool {
	if b == nil || b.forceUnavailable || b.win == nil {
		return false
	}
	return mygo.WebViewAvailable()
}

func (b *MyGoWebViewBackend) UnavailableReason() string {
	if b == nil {
		return "未绑定桌面窗口 WebView 宿主"
	}
	if b.forceUnavailable {
		if b.overrideReason != "" {
			return b.overrideReason
		}
		return "WebView 已被禁用"
	}
	if b.win == nil {
		return "当前为无窗/离线渲染环境，无法挂载原生 WebView 表面"
	}
	if !mygo.WebViewAvailable() {
		switch runtime.GOOS {
		case "windows":
			return "未检测到 WebView2 Runtime 或构建启用了 mygo_nowebview"
		case "linux":
			return "未检测到 WebKitGTK (libwebkit2gtk-4.1 / 4.0) 运行库"
		case "darwin":
			return "当前环境不支持 WKWebView"
		default:
			return "当前平台不支持系统 WebView"
		}
	}
	return ""
}

func (b *MyGoWebViewBackend) Create(opts WebViewCreateOptions) (WebViewInstance, error) {
	if !b.Available() {
		return nil, fmt.Errorf("%w: %s", ErrWebViewUnavailable, b.UnavailableReason())
	}

	isBuiltinSystem := opts.Trust == AppTrustSystem && IsBuiltinSystemAppID(opts.AppID)
	isDeepViewSide := opts.Trust == AppTrustSystem && IsDeepViewSideAppID(opts.AppID) && opts.Origin == DeepViewSideAppOrigin
	pageOpts := mygo.PageOptions{
		// External pages ALWAYS run Untrusted at the mygo layer so they can never
		// invoke window.mygo.window, bound Go methods, or Broadcast events.
		// Built-in Dorothy system Apps (Settings, Memory, Schedule, and Board/Kanban)
		// run strictly scoped to their own dorothy-app:// origin so their offline views
		// can call the narrow dorothySystem.Dispatch / dorothyKanban.Dispatch RPCs
		// (each re-verifying CallerPage + live ViewBinding).
		// GV-03 expanded DeepUI side views run strictly on dorothy-app://deepui-view
		// and can ONLY call dorothyDeepView.Dispatch (verified by VerifyNativeDeepViewPage;
		// both dorothySystem.Dispatch and dorothyKanban.Dispatch reject them).
		Untrusted:  !(isBuiltinSystem || isDeepViewSide),
		ZoomFactor: opts.ZoomFactor,
	}
	if (isBuiltinSystem || isDeepViewSide) && opts.Origin != "" {
		pageOpts.TrustedOrigins = []string{opts.Origin}
	}
	if pageOpts.ZoomFactor <= 0 {
		pageOpts.ZoomFactor = 1.0
	}

	wvOpts := mygo.WebViewOptions{
		URL:             opts.URL,
		BackgroundColor: opts.BackgroundColor,
		Page:            pageOpts,
	}
	wv, err := b.win.NewWebView(wvOpts)
	if err != nil {
		return nil, fmt.Errorf("create mygo webview: %w", err)
	}

	inst := &myGoWebViewInstance{
		wv:         wv,
		currentURL: opts.URL,
		zoom:       pageOpts.ZoomFactor,
	}

	if page := wv.Page(); page != nil {
		// Deny arbitrary permissions and popup windows by default.
		page.SetPermissionHandler(func(mygo.PermissionRequest) bool { return false })
		page.SetWindowOpenHandler(func(mygo.WindowOpenRequest) *mygo.WindowOptions { return nil })

		if opts.OnWillNavigate != nil {
			inst.unsubs = append(inst.unsubs, page.OnWillNavigate(func(e *mygo.NavigateEvent) {
				if e == nil {
					return
				}
				if !opts.OnWillNavigate(e.URL) {
					e.PreventDefault()
				}
			}))
		}
		if opts.OnDidNavigate != nil {
			inst.unsubs = append(inst.unsubs, page.OnDidNavigate(func(u string) {
				inst.mu.Lock()
				inst.currentURL = u
				inst.mu.Unlock()
				opts.OnDidNavigate(u)
			}))
		}
		if opts.OnDidFinishLoad != nil {
			inst.unsubs = append(inst.unsubs, page.OnDidFinishLoad(opts.OnDidFinishLoad))
		}
		if opts.OnDidFailLoad != nil {
			inst.unsubs = append(inst.unsubs, page.OnDidFailLoad(func(le *mygo.LoadError) {
				msg := "load failed"
				if le != nil && strings.TrimSpace(le.Description) != "" {
					msg = le.Description
				}
				opts.OnDidFailLoad(msg)
			}))
		}
		if opts.OnRenderProcessGone != nil {
			inst.unsubs = append(inst.unsubs, page.OnRenderProcessGone(opts.OnRenderProcessGone))
		}

		if opts.HTML != "" {
			base := opts.BaseURL
			if base == "" {
				base = opts.Origin + "/"
			}
			page.LoadHTML(opts.HTML, base)
		}
	}

	return inst, nil
}

type myGoWebViewInstance struct {
	mu         sync.Mutex
	wv         *mygo.WebView
	currentURL string
	zoom       float64
	destroyed  bool
	unsubs     []func()
}

func (i *myGoWebViewInstance) NativeView() ui.NativeWebView {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed || i.wv == nil {
		return nil
	}
	return i.wv
}

func (i *myGoWebViewInstance) URL() string {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	cur := i.currentURL
	i.mu.Unlock()
	if destroyed || wv == nil {
		return cur
	}
	if p := wv.Page(); p != nil {
		if u := p.URL(); u != "" {
			return u
		}
	}
	return cur
}

func (i *myGoWebViewInstance) LoadURL(rawURL string) error {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil || wv.Page() == nil {
		return ErrViewChannelRevoked
	}
	return wv.Page().LoadURL(rawURL)
}

func (i *myGoWebViewInstance) LoadHTML(markup, baseURL string) error {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil || wv.Page() == nil {
		return ErrViewChannelRevoked
	}
	wv.Page().LoadHTML(markup, baseURL)
	return nil
}

func (i *myGoWebViewInstance) Reload() error {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil || wv.Page() == nil {
		return ErrViewChannelRevoked
	}
	wv.Page().Reload()
	return nil
}

func (i *myGoWebViewInstance) Eval(script string) (any, error) {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil || wv.Page() == nil {
		return nil, ErrViewChannelRevoked
	}
	return wv.Page().Eval(script)
}

func (i *myGoWebViewInstance) CapturePage() ([]byte, error) {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil {
		return nil, ErrViewChannelRevoked
	}
	return wv.CapturePage()
}

func (i *myGoWebViewInstance) Focus() {
	i.mu.Lock()
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil {
		return
	}
	wv.Focus()
}

func (i *myGoWebViewInstance) SetZoomFactor(factor float64) {
	if factor <= 0 {
		factor = 1.0
	}
	i.mu.Lock()
	i.zoom = factor
	wv := i.wv
	destroyed := i.destroyed
	i.mu.Unlock()
	if destroyed || wv == nil || wv.Page() == nil {
		return
	}
	wv.Page().SetZoomFactor(factor)
}

func (i *myGoWebViewInstance) ZoomFactor() float64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.zoom
}

func (i *myGoWebViewInstance) Destroy() {
	i.mu.Lock()
	if i.destroyed {
		i.mu.Unlock()
		return
	}
	i.destroyed = true
	unsubs := i.unsubs
	i.unsubs = nil
	wv := i.wv
	i.wv = nil
	i.mu.Unlock()

	for _, off := range unsubs {
		if off != nil {
			off()
		}
	}
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
}

func (i *myGoWebViewInstance) IsDestroyed() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.destroyed || (i.wv != nil && i.wv.IsDestroyed())
}

// --- Unavailable & Simulated Backends (for headless, offscreen, and tests) ---

// UnavailableWebViewBackend explicitly models a host where the system WebView
// runtime is missing or disabled (e.g. Linux without WebKitGTK or Windows with
// -tags mygo_nowebview).
type UnavailableWebViewBackend struct {
	Reason string
}

func (u UnavailableWebViewBackend) Name() string    { return "unavailable" }
func (u UnavailableWebViewBackend) Available() bool { return false }
func (u UnavailableWebViewBackend) UnavailableReason() string {
	if strings.TrimSpace(u.Reason) != "" {
		return u.Reason
	}
	return "当前环境未提供系统 WebView 运行时，已降级为原生安全面板"
}
func (u UnavailableWebViewBackend) Create(WebViewCreateOptions) (WebViewInstance, error) {
	return nil, fmt.Errorf("%w: %s", ErrWebViewUnavailable, u.UnavailableReason())
}

// FakeWebViewBackend is a deterministic in-memory WebView host adapter used in
// automated tests and offline rendering verification (D158).
type FakeWebViewBackend struct {
	mu              sync.Mutex
	available       bool
	unavailMsg      string
	failCreate      error
	asyncFinishLoad bool
	created         []*FakeWebViewInstance
	createCalls     int
	destroyCalls    int
}

// NewFakeWebViewBackend constructs an available simulated WebView host adapter.
func NewFakeWebViewBackend() *FakeWebViewBackend {
	return &FakeWebViewBackend{available: true}
}

func (f *FakeWebViewBackend) Name() string { return "fake-simulated" }

func (f *FakeWebViewBackend) SetAvailable(ok bool, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.available = ok
	f.unavailMsg = reason
}

func (f *FakeWebViewBackend) SetFailCreate(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCreate = err
}

// SetAsyncFinishLoad controls whether Create defers OnDidFinishLoad (mimicking
// real async native WebView2/WKWebView/WebKitGTK mounting).
func (f *FakeWebViewBackend) SetAsyncFinishLoad(async bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asyncFinishLoad = async
}

func (f *FakeWebViewBackend) Available() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available
}

func (f *FakeWebViewBackend) UnavailableReason() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.available {
		return ""
	}
	if strings.TrimSpace(f.unavailMsg) != "" {
		return f.unavailMsg
	}
	return "模拟 WebView 不可用"
}

func (f *FakeWebViewBackend) Create(opts WebViewCreateOptions) (WebViewInstance, error) {
	f.mu.Lock()
	if !f.available {
		msg := f.unavailMsg
		if msg == "" {
			msg = "模拟 WebView 不可用"
		}
		f.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrWebViewUnavailable, msg)
	}
	if f.failCreate != nil {
		err := f.failCreate
		f.mu.Unlock()
		return nil, err
	}
	f.createCalls++
	asyncFinish := f.asyncFinishLoad
	zoom := opts.ZoomFactor
	if zoom <= 0 {
		zoom = 1.0
	}
	curURL := opts.URL
	if curURL == "" && opts.BaseURL != "" {
		curURL = opts.BaseURL
	}
	inst := &FakeWebViewInstance{
		backend:     f,
		opts:        opts,
		url:         curURL,
		html:        opts.HTML,
		zoom:        zoom,
		finishCb:    opts.OnDidFinishLoad,
		willNavCb:   opts.OnWillNavigate,
		didNavCb:    opts.OnDidNavigate,
		failCb:      opts.OnDidFailLoad,
		crashCb:     opts.OnRenderProcessGone,
		onMessageCb: opts.OnMessage,
	}
	f.created = append(f.created, inst)
	f.mu.Unlock()

	if !asyncFinish && inst.finishCb != nil {
		inst.finishCb()
	}
	return inst, nil
}

// Instances returns all FakeWebViewInstance objects created by this backend.
func (f *FakeWebViewBackend) Instances() []*FakeWebViewInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*FakeWebViewInstance, len(f.created))
	copy(out, f.created)
	return out
}

// Stats returns (createCalls, destroyCalls, liveCount).
func (f *FakeWebViewBackend) Stats() (created, destroyed, live int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, inst := range f.created {
		if !inst.IsDestroyed() {
			live++
		}
	}
	return f.createCalls, f.destroyCalls, live
}

// FakeWebViewInstance is a single simulated WebView instance created by
// FakeWebViewBackend.
type FakeWebViewInstance struct {
	mu           sync.Mutex
	backend      *FakeWebViewBackend
	opts         WebViewCreateOptions
	url          string
	html         string
	zoom         float64
	destroyed    bool
	reloadCount  int
	focusCount   int
	captureCount int
	evalHistory  []string
	evalFn       func(string) (any, error)
	captureFn    func() ([]byte, error)
	willNavCb    func(string) bool
	didNavCb     func(string)
	finishCb     func()
	failCb       func(string)
	crashCb      func(string)
	onMessageCb  func(string) (string, error)
}

func (fi *FakeWebViewInstance) NativeView() ui.NativeWebView { return nil }

func (fi *FakeWebViewInstance) URL() string {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.url
}

func (fi *FakeWebViewInstance) HTML() string {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.html
}

func (fi *FakeWebViewInstance) LoadURL(rawURL string) error {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return ErrViewChannelRevoked
	}
	willNav := fi.willNavCb
	didNav := fi.didNavCb
	finish := fi.finishCb
	fi.mu.Unlock()

	if willNav != nil && !willNav(rawURL) {
		return ErrViewOriginMismatch
	}
	fi.mu.Lock()
	fi.url = rawURL
	fi.mu.Unlock()
	if didNav != nil {
		didNav(rawURL)
	}
	if finish != nil {
		finish()
	}
	return nil
}

func (fi *FakeWebViewInstance) LoadHTML(markup, baseURL string) error {
	asyncFinish := false
	if fi.backend != nil {
		fi.backend.mu.Lock()
		asyncFinish = fi.backend.asyncFinishLoad
		fi.backend.mu.Unlock()
	}
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return ErrViewChannelRevoked
	}
	fi.html = markup
	if baseURL != "" {
		fi.url = baseURL
	}
	finish := fi.finishCb
	fi.mu.Unlock()
	if !asyncFinish && finish != nil {
		finish()
	}
	return nil
}

func (fi *FakeWebViewInstance) Reload() error {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return ErrViewChannelRevoked
	}
	fi.reloadCount++
	finish := fi.finishCb
	fi.mu.Unlock()
	if finish != nil {
		finish()
	}
	return nil
}

func (fi *FakeWebViewInstance) Eval(script string) (any, error) {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return nil, ErrViewChannelRevoked
	}
	fi.evalHistory = append(fi.evalHistory, script)
	fn := fi.evalFn
	fi.mu.Unlock()
	if fn != nil {
		return fn(script)
	}
	return "ok", nil
}

func (fi *FakeWebViewInstance) CapturePage() ([]byte, error) {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return nil, ErrViewChannelRevoked
	}
	fi.captureCount++
	fn := fi.captureFn
	fi.mu.Unlock()
	if fn != nil {
		return fn()
	}
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 247, G: 234, B: 239, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SetEvalHandler installs a deterministic script handler for simulated WebView
// observation and bridge tests (D158).
func (fi *FakeWebViewInstance) SetEvalHandler(fn func(string) (any, error)) {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	fi.evalFn = fn
}

// SetCaptureHandler installs a deterministic PNG capture handler for simulated
// screenshot/crop/HiDPI tests (D158).
func (fi *FakeWebViewInstance) SetCaptureHandler(fn func() ([]byte, error)) {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	fi.captureFn = fn
}

// EvalHistory returns a copy of scripts evaluated on this fake instance.
func (fi *FakeWebViewInstance) EvalHistory() []string {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	out := make([]string, len(fi.evalHistory))
	copy(out, fi.evalHistory)
	return out
}

// CaptureCount returns how many times CapturePage was called on this fake instance.
func (fi *FakeWebViewInstance) CaptureCount() int {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.captureCount
}

func (fi *FakeWebViewInstance) Focus() {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	if !fi.destroyed {
		fi.focusCount++
	}
}

func (fi *FakeWebViewInstance) SetZoomFactor(factor float64) {
	if factor <= 0 {
		factor = 1.0
	}
	fi.mu.Lock()
	defer fi.mu.Unlock()
	fi.zoom = factor
}

func (fi *FakeWebViewInstance) ZoomFactor() float64 {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.zoom
}

func (fi *FakeWebViewInstance) Destroy() {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return
	}
	fi.destroyed = true
	b := fi.backend
	fi.mu.Unlock()
	if b != nil {
		b.mu.Lock()
		b.destroyCalls++
		b.mu.Unlock()
	}
}

func (fi *FakeWebViewInstance) IsDestroyed() bool {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.destroyed
}

// ReloadCount returns how many times Reload was called on this fake instance.
func (fi *FakeWebViewInstance) ReloadCount() int {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.reloadCount
}

// FocusCount returns how many times Focus was called on this fake instance.
func (fi *FakeWebViewInstance) FocusCount() int {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return fi.focusCount
}

// SimulateNavigation mimics a page-initiated navigation (e.g. redirect or link
// click inside the WebView) to verify origin-change channel revocation (V2-07).
func (fi *FakeWebViewInstance) SimulateNavigation(nextURL string) {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return
	}
	fi.url = nextURL
	cb := fi.didNavCb
	fi.mu.Unlock()
	if cb != nil {
		cb(nextURL)
	}
}

// SimulateRenderCrash mimics a WebView render-process crash so tests can verify
// graceful degradation without impacting Core or main chat.
func (fi *FakeWebViewInstance) SimulateRenderCrash(reason string) {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return
	}
	cb := fi.crashCb
	fi.mu.Unlock()
	if cb != nil {
		cb(reason)
	}
}

// TriggerFinishLoad fires OnDidFinishLoad explicitly for async mount tests.
func (fi *FakeWebViewInstance) TriggerFinishLoad() {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return
	}
	cb := fi.finishCb
	fi.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// CheckWillNavigate invokes OnWillNavigate directly to test preflight rules.
func (fi *FakeWebViewInstance) CheckWillNavigate(targetURL string) bool {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return false
	}
	cb := fi.willNavCb
	fi.mu.Unlock()
	if cb == nil {
		return true
	}
	return cb(targetURL)
}

// SimulateMessage mimics a page calling window.mygo.call("dorothySystem.Dispatch", rawJSON)
// inside the WebView so automated tests exercise the complete interactive HTML -> Host -> Core loop.
func (fi *FakeWebViewInstance) SimulateMessage(rawJSON string) (string, error) {
	fi.mu.Lock()
	if fi.destroyed {
		fi.mu.Unlock()
		return "", ErrViewChannelRevoked
	}
	cb := fi.onMessageCb
	fi.mu.Unlock()
	if cb == nil {
		return "", ErrViewActionForbidden
	}
	return cb(rawJSON)
}

// --- Built-in P2-14 local sample HTML pages (offline, zero network deps) ---

// RenderSampleHTML renders a self-contained offline HTML document for one of
// Dorothy's P2-14 sample pages. It strictly consumes ViewSnapshotProjection so
// no IPC tokens, paths, or credentials ever enter the WebView DOM.
func RenderSampleHTML(appID string, proj ViewSnapshotProjection, dark bool) string {
	return RenderSideAppHTML(SideAppDescriptor{AppID: appID}, proj, dark)
}

// RenderSideAppHTML renders self-contained offline HTML for a SideAppDescriptor,
// including Title and DetailSummary for read-only detail views so live native
// WebViews match offline simulated previews.
func RenderSideAppHTML(desc SideAppDescriptor, proj ViewSnapshotProjection, dark bool) string {
	if _, isBuiltinSys := LookupSystemAppSpec(desc.AppID); isBuiltinSys {
		return RenderSystemAppHTML(desc.AppID, SystemAppProjection{Base: proj}, dark)
	}
	appID := desc.AppID
	themeAttr := "light"
	if dark {
		themeAttr = "dark"
	}
	themeVars := buildWebViewThemeVars(dark, proj.FontSize, proj.FontFamily)

	pageTitle := strings.TrimSpace(desc.Title)
	if pageTitle == "" {
		pageTitle = appID
	}

	var body strings.Builder
	switch appID {
	case SampleAppSettingsID:
		agentLabel := "待连接"
		if proj.AgentConnected {
			agentLabel = "已连接"
		}
		fmt.Fprintf(&body,
			`<h1>设置样例（WebView 容器验证）</h1>
<p class="muted">本页为 P2-14 本地系统样例页，现有原生设置入口继续保留。</p>
<div class="card">
  <div><strong>主题：</strong>%s</div>
  <div><strong>字号：</strong>%d px（%s）</div>
  <div><strong>当前底座：</strong>%s / %s（%s）</div>
  <div><strong>活跃提醒：</strong>%d 条</div>
</div>`,
			html.EscapeString(proj.Theme),
			proj.FontSize,
			html.EscapeString(proj.FontFamily),
			html.EscapeString(string(proj.HarnessKind)),
			html.EscapeString(proj.Model),
			agentLabel,
			proj.ActiveReminder,
		)
	case SampleAppBoardID:
		body.WriteString(`<h1>看板样例（WebView 容器验证）</h1>
<p class="muted">共用侧边容器的本地样例页，展示受限任务快照，点击刷新不唤醒模型。</p>`)
		for _, t := range proj.Tasks {
			fmt.Fprintf(&body,
				`<div class="card" data-task-id="%s"><strong>%s</strong> <span class="badge">%s</span><div class="muted">%s</div></div>`,
				html.EscapeString(t.ID),
				html.EscapeString(t.Title),
				html.EscapeString(t.Status),
				html.EscapeString(t.ID),
			)
		}
	case SampleAppExternalID:
		body.WriteString(`<h1>外部写作样例（沙箱外部页）</h1>
<p class="muted">来源：外部网页（Untrusted）。默认零系统特权，不能冒充设置页或读取全局凭据。</p>
<div class="card">
  <p id="para-1">第一段：外部页面仅在获准时提供带来源标记的草稿引用。</p>
  <p id="para-2">第二段：导航换源或关闭视图后，旧视图通道与选区引用立即失效。</p>
</div>`)
	default:
		fmt.Fprintf(&body,
			`<h1>%s</h1><p class="muted">只读详情视图（打开历史卡片不重放已执行写操作）。</p>`,
			html.EscapeString(pageTitle),
		)
		if summary := strings.TrimSpace(desc.DetailSummary); summary != "" {
			fmt.Fprintf(&body,
				`<div class="card"><pre style="white-space:pre-wrap;margin:0;font:inherit">%s</pre></div>`,
				html.EscapeString(summary),
			)
		}
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN" data-theme="%s">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<title>Dorothy Side App - %s</title>
<style>
%s
  body { margin: 0; padding: 16px; background: var(--doro-canvas); color: var(--doro-text); font: 14px/1.6 system-ui, -apple-system, sans-serif; }
  h1 { font-size: 16px; margin: 0 0 8px 0; }
  .muted { color: var(--doro-text-muted); font-size: 12.5px; margin: 0 0 12px 0; }
  .card { background: var(--doro-surface); border: 1px solid var(--doro-line); border-radius: 10px; padding: 12px; margin-bottom: 10px; }
  .badge { display: inline-block; padding: 1px 8px; border-radius: 99px; background: var(--doro-primary); color: var(--doro-on-primary); font-size: 11px; font-weight: 600; margin-left: 6px; }
  button:focus-visible, input:focus-visible, select:focus-visible, textarea:focus-visible, a:focus-visible, [tabindex]:focus-visible { outline: 2px solid var(--doro-focus); outline-offset: 2px; }
%s
</style>
</head>
<body data-offline="true" data-theme="%s">%s</body>
</html>`,
		themeAttr, html.EscapeString(pageTitle), themeVars, webviewSROnlyCSS(), themeAttr, renderWebViewMainRoot(body.String()),
	)
}

// --- Platform Constraints & D158 Verification Diagnostics ---

// PlatformWebViewReport records the runtime drawing, tray, and WebView
// constraints along with explicit D158 automated vs 待实测 boundaries.
type PlatformWebViewReport struct {
	OS                     string
	Arch                   string
	BackendName            string
	WebViewAvailable       bool
	UnavailableReason      string
	TrayActive             bool
	OffscreenRenderNote    string
	RealDesktopPendingD158 []string
}

// CurrentPlatformWebViewReport summarizes current runtime capabilities and
// explicit D158 real-device verification gaps for Issue #16 / PR evidence.
func CurrentPlatformWebViewReport(backend WebViewBackend, trayActive bool) PlatformWebViewReport {
	name := "unavailable"
	avail := false
	reason := ""
	if backend != nil {
		name = backend.Name()
		avail = backend.Available()
		reason = backend.UnavailableReason()
	}
	return PlatformWebViewReport{
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		BackendName:         name,
		WebViewAvailable:    avail,
		UnavailableReason:   reason,
		TrayActive:          trayActive,
		OffscreenRenderNote: "ui.RenderViewPNG / ui.Render rasterizes pure-Go mygo/ui nodes only; real embedded WebView pixels require live-window WebView.CapturePage()",
		RealDesktopPendingD158: []string{
			"Windows WebView2 embedding, DirectComposition layering, Chinese IME candidate placement, HiDPI scaling, focus/tray round-trip (待实测)",
			"macOS WKWebView surface compositing, NSTextInputClient IME, Retina scaling, NSStatusBar tray behavior (待实测)",
			"Linux WebKitGTK 4.1/4.0 embedding, GTK IM (Fcitx5/IBus), X11/Wayland zoom/clip, libayatana-appindicator3 tray fallback (待实测)",
		},
	}
}
