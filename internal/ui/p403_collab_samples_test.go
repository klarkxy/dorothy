package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/png"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CollabSurfaceKind identifies the two collaboration surfaces verified in P4-03 / V4-03.
type CollabSurfaceKind string

const (
	SurfaceWriting       CollabSurfaceKind = "writing"
	SurfaceVideoTimeline CollabSurfaceKind = "video_timeline"
)

// CollabCapabilityMode records the explicit capability tier for each surface
// (Issue #34, V4-03: writing and timeline MUST record writable, read-only, or
// sample-only capabilities separately, without building a full editor).
type CollabCapabilityMode string

const (
	CollabModeWritable   CollabCapabilityMode = "writable"
	CollabModeReadOnly   CollabCapabilityMode = "readonly"
	CollabModeSampleOnly CollabCapabilityMode = "sample_only"
)

// CollabSurfaceCapability documents the explicit capability boundary of a
// writing or video timeline collaboration surface (D151, D152, V4-03).
type CollabSurfaceCapability struct {
	Surface             CollabSurfaceKind     `json:"surface"`
	AppID               string                `json:"app_id"`
	Title               string                `json:"title"`
	Origin              string                `json:"origin"`
	Mode                CollabCapabilityMode  `json:"mode"`
	WriteCapability     CollabWriteCapability `json:"write_capability"`
	ObservationPrimary  string                `json:"observation_primary"`
	AppContextEnabled   bool                  `json:"app_context_enabled"`
	TimecodeToolEnabled bool                  `json:"timecode_tool_enabled"`
	FullEditorBuilt     bool                  `json:"full_editor_built"` // invariant: always false (D152)
	AllowedOperations   []string              `json:"allowed_operations"`
	Limitations         []string              `json:"limitations"`
}

// CollabCapabilityMatrix separates writing and timeline capability records so
// neither surface overclaims write support or a full vertical editor (V4-03, D152).
type CollabCapabilityMatrix struct {
	Writing         CollabSurfaceCapability `json:"writing"`
	Timeline        CollabSurfaceCapability `json:"timeline"`
	FullEditorBuilt bool                    `json:"full_editor_built"`
}

// CollabVerificationCheck records one D158 automated/simulated or pending real-machine item.
type CollabVerificationCheck struct {
	Platform   string `json:"platform"`
	Surface    string `json:"surface"`
	Capability string `json:"capability"`
	Status     string `json:"status"` // "自动化通过", "仅模拟／离线", "待实测"
	Notes      string `json:"notes"`
}

// CollabVerificationMatrix summarizes P4-03 / V4-03 development-phase verification
// versus real-page / real-machine verification items per D158.
type CollabVerificationMatrix struct {
	HostOS          string                    `json:"host_os"`
	HostArch        string                    `json:"host_arch"`
	FullEditorBuilt bool                      `json:"full_editor_built"`
	AutomatedChecks []CollabVerificationCheck `json:"automated_checks"`
	RealMachineGaps []CollabVerificationCheck `json:"real_machine_gaps"`
}

// BuildP403VerificationMatrix returns a static, documentation-oriented D158
// metadata snapshot separating offline/simulated automated checks from pending
// real-page / real-machine verification items (`待实测`). It is NOT a live
// runtime probe.
func BuildP403VerificationMatrix() CollabVerificationMatrix {
	plat := runtime.GOOS + "/" + runtime.GOARCH
	automated := []CollabVerificationCheck{
		{
			Platform:   plat,
			Surface:    "writing+timeline",
			Capability: "chitchat_idle_continuous_edit_zero_capture",
			Status:     "自动化通过",
			Notes:      "Ordinary chitchat, background reminders/events, continuous editing, zoom, and local undo cause 0 page captures, 0 WebView probes, 0 App Context queries, and 0 spurious model turns (V4-03).",
		},
		{
			Platform:   plat,
			Surface:    "writing",
			Capability: "universal_observation_first_zero_screenshot",
			Status:     "自动化通过",
			Notes:      "Local static HTML writing page uses generic WebView focus observation first with 0 App Context calls and 0 screenshots when text selection or caret suffices (V4-03).",
		},
		{
			Platform:   plat,
			Surface:    "writing",
			Capability: "owner_edit_after_send_conflict_and_managed_writeback",
			Status:     "自动化通过",
			Notes:      "Owner editing after send yields suggestion + unified diff against original/current text, preserves owner draft on version/target/auth mismatch, and permits managed write-back only when target, revision, and authorization all match (V4-03).",
		},
		{
			Platform:   plat,
			Surface:    "video_timeline",
			Capability: "timeline_clip_locate_and_no_timecode_guessing",
			Status:     "仅模拟／离线",
			Notes:      "Fixed Canvas timeline fixture locates clip ID, verified timecode, and limited adjacent clips via optional App Context or authorized Timecode Tool (0 screenshots when clip ref suffices); missing reliable timecode never guesses exact timecode/frame/motion/audio (V4-03).",
		},
		{
			Platform:   plat,
			Surface:    "writing+timeline",
			Capability: "selection_caret_focus_zoom_undo_close_matrix",
			Status:     "仅模拟／离线",
			Notes:      "Verified selection, caret, composer blur preservation, cross-tab focus switching without target drift, zoom/HiDPI crop accuracy, monotonic-revision undo, and page-close invalidation with full telemetry.",
		},
	}

	var gaps []CollabVerificationCheck
	for _, p := range []string{"windows/amd64", "darwin/arm64", "linux/amd64"} {
		gaps = append(gaps,
			CollabVerificationCheck{
				Platform:   p,
				Surface:    "writing",
				Capability: "real_writing_pages_roundtrip_and_ime",
				Status:     "待实测",
				Notes:      "Verify real web editors (Notion, Google Docs, Feishu/Obsidian web views) with real native WebView blur preservation, CJK IME composition, undo/redo shortcuts, and live ACP model round-trip.",
			},
			CollabVerificationCheck{
				Platform:   p,
				Surface:    "video_timeline",
				Capability: "real_nle_canvas_timeline_roundtrip_and_hidpi",
				Status:     "待实测",
				Notes:      "Verify real Canvas/WebGL timeline web apps on native desktop WebView2/WKWebView/WebKitGTK with physical HiDPI scaling, zoom gestures, and real authorized media/timecode tools.",
			},
		)
	}

	return CollabVerificationMatrix{
		HostOS:          runtime.GOOS,
		HostArch:        runtime.GOARCH,
		FullEditorBuilt: false,
		AutomatedChecks: automated,
		RealMachineGaps: gaps,
	}
}

// --- 1. Local Static Writing Page Sample (P4-03) ---

// WritingParagraph represents one addressable text paragraph in the static writing sample.
type WritingParagraph struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// WritingSampleOptions configures a local static writing page fixture.
// This is strictly a lightweight validation fixture, NOT a full text editor (D152).
type WritingSampleOptions struct {
	AppID                      string
	Title                      string
	Origin                     string
	Mode                       CollabCapabilityMode
	WriteCapability            CollabWriteCapability
	EnableAppContext           bool
	AuthorizedForWrite         bool
	ServeHistoricalRevSnapshot bool // if true, context.provide can return an older revision snapshot from undo history
	DevicePixelRatio           float64
	InitialZoom                float64
}

type writingUndoEntry struct {
	docID    string
	paraID   string
	prevText string
	prevRev  string
}

type writingSampleDoc struct {
	id            string
	title         string
	savedRevision string
	draftRevision int
	dirty         bool
	anchorValid   bool
	paragraphs    []WritingParagraph
	revSnapshots  map[string]map[string]string // rev -> paraID -> text
}

// WritingSamplePage models a local static HTML writing page mounted in Dorothy's
// side WebView container for P4-03 / V4-03 verification.
// It supports both read-only ordinary HTML pages (generic WebView observation
// only) and optional App Context + scoped revision-checked draft write-back.
type WritingSamplePage struct {
	mu sync.Mutex

	appID                      string
	title                      string
	origin                     string
	mode                       CollabCapabilityMode
	writeCap                   CollabWriteCapability
	appContextEnabled          bool
	authorizedForWrite         bool
	serveHistoricalRevSnapshot bool

	sidebar  *SidebarManager
	observer *WebViewObserver
	tsBridge *TSBridgeHost

	viewID      string
	navEpoch    uint64
	instance    *FakeWebViewInstance
	activeDocID string
	docs        map[string]*writingSampleDoc
	undoStack   []writingUndoEntry

	// Current local selection/caret state inside the page (never polled by host).
	selectedParaID   string
	selectionKind    SelectionKind
	startOffset      int
	endOffset        int
	sensitiveFocused bool
	zoomFactor       float64
	dpr              float64
	viewportW        float64
	viewportH        float64

	providerCalls  int
	writeCalls     int
	localEditCount int
	undoCount      int
	zoomCount      int
}

// RenderWritingSampleHTML renders a deterministic, local static HTML page for
// ordinary text observation tests (zero external network assets, no full editor).
func RenderWritingSampleHTML(title string, paragraphs []WritingParagraph) string {
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title></head><body data-surface=\"writing-sample\" data-full-editor=\"false\">")
	b.WriteString("<main role=\"main\"><h1>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h1><article id=\"draft-editor\" role=\"textbox\" contenteditable=\"true\">")
	for _, p := range paragraphs {
		fmt.Fprintf(&b, "<p id=%q data-anchor=%q>%s</p>", p.ID, p.ID, html.EscapeString(p.Text))
	}
	b.WriteString("</article>")
	b.WriteString("<aside><label for=\"api-token\">Private Token</label><input id=\"api-token\" name=\"api_token\" type=\"password\" autocomplete=\"current-password\" value=\"secret-never-export\"/></aside>")
	b.WriteString("</main></body></html>")
	return b.String()
}

// MountWritingSamplePage mounts the local static writing page into SidebarManager
// and installs read-only WebView observation probes (and optional App Context if enabled).
func MountWritingSamplePage(
	sidebar *SidebarManager,
	tsBridge *TSBridgeHost,
	proj ViewSnapshotProjection,
	opts WritingSampleOptions,
) (*WritingSamplePage, *SideAppSnapshot, error) {
	if sidebar == nil {
		return nil, nil, errors.New("writing sample: sidebar manager is required")
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = "p403-writing-sample"
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "静态写作样例页"
	}
	origin := strings.TrimSpace(opts.Origin)
	if origin == "" {
		origin = "https://writing-sample.local.invalid"
	}
	mode := opts.Mode
	if mode == "" {
		if opts.WriteCapability == WriteCapScopedRevisionPatch {
			mode = CollabModeWritable
		} else {
			mode = CollabModeReadOnly
		}
	}
	writeCap := opts.WriteCapability
	if writeCap == "" {
		if mode == CollabModeWritable {
			writeCap = WriteCapScopedRevisionPatch
		} else {
			writeCap = WriteCapNone
		}
	}
	dpr := opts.DevicePixelRatio
	if dpr <= 0 {
		dpr = 1.0
	}
	zoom := opts.InitialZoom
	if zoom <= 0 {
		zoom = 1.0
	}

	docA := &writingSampleDoc{
		id:            "doc:essay-a",
		title:         "协作工作台设计笔记",
		savedRevision: "12",
		draftRevision: 15,
		dirty:         true,
		anchorValid:   true,
		paragraphs: []WritingParagraph{
			{ID: "para-1", Text: "第一段：协作工作台把对话、任务和外部页面放在同一套受控交互里。"},
			{ID: "para-2", Text: "第二段：这是一段在开发期用于验证选区建议与版本冲突保护的冗长草稿句子，包含重复修辞，需要精简得更清晰直接。"},
			{ID: "para-3", Text: "第三段：当主人继续编辑时，系统必须保留现稿并展示差异，不能静默覆盖未保存内容。"},
		},
		revSnapshots: make(map[string]map[string]string),
	}
	docA.snapshotCurrentLocked()

	docB := &writingSampleDoc{
		id:            "doc:essay-b",
		title:         "第二篇独立草稿",
		savedRevision: "4",
		draftRevision: 4,
		dirty:         false,
		anchorValid:   true,
		paragraphs: []WritingParagraph{
			{ID: "para-1", Text: "文章 B 的独立首段内容，在切换文档或切页时绝对不能被文章 A 的请求串改。"},
		},
		revSnapshots: make(map[string]map[string]string),
	}
	docB.snapshotCurrentLocked()

	p := &WritingSamplePage{
		appID:                      appID,
		title:                      title,
		origin:                     origin,
		mode:                       mode,
		writeCap:                   writeCap,
		appContextEnabled:          opts.EnableAppContext,
		authorizedForWrite:         opts.AuthorizedForWrite,
		serveHistoricalRevSnapshot: opts.ServeHistoricalRevSnapshot,
		sidebar:                    sidebar,
		observer:                   sidebar.Observer(),
		tsBridge:                   tsBridge,
		activeDocID:                docA.id,
		docs: map[string]*writingSampleDoc{
			docA.id: docA,
			docB.id: docB,
		},
		selectedParaID: "para-2",
		selectionKind:  SelectionNone,
		zoomFactor:     zoom,
		dpr:            dpr,
		viewportW:      800,
		viewportH:      600,
	}

	staticHTML := RenderWritingSampleHTML(docA.title, docA.paragraphs)
	snap, err := sidebar.OpenExternalApp(SideAppDescriptor{
		AppID:    appID,
		Title:    title,
		Subtitle: "P4-03 本地静态写作样例（非完整编辑器）",
		Origin:   origin,
		ReadOnly: mode != CollabModeWritable,
		AllowedActions: map[ViewAction]bool{
			ViewActionAttachDraft:  true,
			ViewActionSelectObject: true,
		},
		GrantedObjects: map[string]bool{
			docA.id: true,
			docB.id: true,
		},
		CustomHTML: staticHTML,
	}, proj, false)
	if err != nil {
		return nil, nil, err
	}

	binding, ok := sidebar.BindingFor(appID)
	if !ok {
		return nil, nil, ErrViewNotFound
	}
	p.viewID = binding.ViewID
	p.navEpoch = binding.NavEpoch

	if inst := findFakeWebViewForViewID(sidebar, binding.ViewID); inst != nil {
		p.instance = inst
		inst.SetZoomFactor(zoom)
		inst.SetEvalHandler(p.handleObserveProbe)
		inst.SetCaptureHandler(p.captureSyntheticPNG)
	}

	if opts.EnableAppContext && tsBridge != nil {
		if err := tsBridge.ConfigureViewGrant(TSBridgeGrant{
			ViewID:  binding.ViewID,
			Origin:  binding.Origin,
			Enabled: true,
			AllowedMethods: map[BridgeMethod]bool{
				BridgeMethodContextProvide: true,
				BridgeMethodChatAttach:     true,
				BridgeMethodUIGetTheme:     true,
			},
			AllowedObjects: map[string]bool{
				docA.id: true,
				docB.id: true,
			},
			Timeout: 500 * time.Millisecond,
		}); err != nil {
			sidebar.CloseApp(appID)
			return nil, nil, err
		}
		if _, err := tsBridge.RegisterContextProvider(binding.ViewID, binding.NavEpoch, binding.Origin, binding.ChannelToken, p.handleContextQuery); err != nil {
			sidebar.CloseApp(appID)
			return nil, nil, err
		}
	}

	return p, snap, nil
}

func (d *writingSampleDoc) snapshotCurrentLocked() {
	rev := strconv.Itoa(d.draftRevision)
	snap := make(map[string]string, len(d.paragraphs))
	for _, para := range d.paragraphs {
		snap[para.ID] = para.Text
	}
	d.revSnapshots[rev] = snap
}

func (d *writingSampleDoc) paragraphTextLocked(paraID string) (string, int, bool) {
	for idx, para := range d.paragraphs {
		if para.ID == paraID {
			return para.Text, idx, true
		}
	}
	return "", -1, false
}

func (p *WritingSamplePage) AppID() string  { return p.appID }
func (p *WritingSamplePage) ViewID() string { return p.viewID }
func (p *WritingSamplePage) Origin() string { return p.origin }
func (p *WritingSamplePage) WebView() *FakeWebViewInstance {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.instance
}

// Capability returns the explicit P4-03 capability boundary record for this writing sample.
func (p *WritingSamplePage) Capability() CollabSurfaceCapability {
	p.mu.Lock()
	defer p.mu.Unlock()

	ops := []string{"universal_focus_observe", "universal_snapshot_observe", "copyable_suggestion_diff"}
	lims := []string{"local_static_sample_fixture_real_editor_pending_live_test", "no_full_text_editor_built"}
	if p.appContextEnabled {
		ops = append(ops, "optional_app_context_revision_query")
	} else {
		lims = append(lims, "no_app_context_provider_universal_observation_only")
	}
	if p.mode == CollabModeWritable && p.writeCap == WriteCapScopedRevisionPatch && p.authorizedForWrite {
		ops = append(ops, "scoped_revision_checked_draft_patch", "explicit_save_receipt")
	} else {
		lims = append(lims, "readonly_or_unauthorized_no_direct_writeback")
	}
	return CollabSurfaceCapability{
		Surface:             SurfaceWriting,
		AppID:               p.appID,
		Title:               p.title,
		Origin:              p.origin,
		Mode:                p.mode,
		WriteCapability:     p.writeCap,
		ObservationPrimary:  "universal_webview",
		AppContextEnabled:   p.appContextEnabled,
		TimecodeToolEnabled: false,
		FullEditorBuilt:     false,
		AllowedOperations:   ops,
		Limitations:         lims,
	}
}

// SelectParagraphRange simulates the owner highlighting a range of text inside a
// paragraph. Records only lightweight local focus metadata (ZERO reads, ZERO captures, ZERO model turns).
func (p *WritingSamplePage) SelectParagraphRange(paraID string, startOffset, endOffset int) (*LocalFocusRef, error) {
	p.mu.Lock()
	doc := p.docs[p.activeDocID]
	if doc == nil {
		p.mu.Unlock()
		return nil, errors.New("writing sample: active document not found")
	}
	txt, _, ok := doc.paragraphTextLocked(paraID)
	if !ok {
		p.mu.Unlock()
		return nil, fmt.Errorf("writing sample: paragraph %q not found", paraID)
	}
	runes := []rune(txt)
	if startOffset < 0 {
		startOffset = 0
	}
	if endOffset <= 0 || endOffset > len(runes) {
		endOffset = len(runes)
	}
	if startOffset > endOffset {
		startOffset = 0
	}
	p.selectedParaID = paraID
	p.selectionKind = SelectionRange
	p.startOffset = startOffset
	p.endOffset = endOffset
	p.sensitiveFocused = false
	docID := doc.id
	rev := strconv.Itoa(doc.draftRevision)
	fp := fmt.Sprintf("fp-%s-%s-r%s", docID, paraID, rev)
	p.mu.Unlock()

	return p.observer.RecordLocalFocus(p.appID, LocalFocusInput{
		ControlKind:      ControlContentEditable,
		Role:             "textbox",
		Label:            "静态写作正文区",
		ObjectID:         docID,
		NodeID:           paraID,
		NodeFingerprint:  fp,
		DocumentRevision: rev,
		SelectionKind:    SelectionRange,
		StartOffset:      startOffset,
		EndOffset:        endOffset,
		RangeLabel:       paraID,
	})
}

// PlaceCaret simulates placing a collapsed text cursor (no highlighted range) in a paragraph.
func (p *WritingSamplePage) PlaceCaret(paraID string, offset int) (*LocalFocusRef, error) {
	p.mu.Lock()
	doc := p.docs[p.activeDocID]
	if doc == nil {
		p.mu.Unlock()
		return nil, errors.New("writing sample: active document not found")
	}
	txt, _, ok := doc.paragraphTextLocked(paraID)
	if !ok {
		p.mu.Unlock()
		return nil, fmt.Errorf("writing sample: paragraph %q not found", paraID)
	}
	runes := []rune(txt)
	if offset < 0 {
		offset = 0
	}
	if offset > len(runes) {
		offset = len(runes)
	}
	p.selectedParaID = paraID
	p.selectionKind = SelectionCaret
	p.startOffset = offset
	p.endOffset = offset
	p.sensitiveFocused = false
	docID := doc.id
	rev := strconv.Itoa(doc.draftRevision)
	fp := fmt.Sprintf("fp-%s-%s-r%s", docID, paraID, rev)
	p.mu.Unlock()

	return p.observer.RecordLocalFocus(p.appID, LocalFocusInput{
		ControlKind:      ControlContentEditable,
		Role:             "textbox",
		Label:            "静态写作正文区",
		ObjectID:         docID,
		NodeID:           paraID,
		NodeFingerprint:  fp,
		DocumentRevision: rev,
		SelectionKind:    SelectionCaret,
		StartOffset:      offset,
		EndOffset:        offset,
		RangeLabel:       fmt.Sprintf("%s@caret:%d", paraID, offset),
	})
}

// FocusSensitivePasswordField simulates focusing the password input on the page.
func (p *WritingSamplePage) FocusSensitivePasswordField() (*LocalFocusRef, error) {
	p.mu.Lock()
	p.sensitiveFocused = true
	p.selectionKind = SelectionCaret
	p.mu.Unlock()

	return p.observer.RecordLocalFocus(p.appID, LocalFocusInput{
		ControlKind:   ControlPassword,
		Role:          "textbox",
		Label:         "Private Token",
		FieldName:     "api_token",
		InputType:     "password",
		Autocomplete:  "current-password",
		NodeID:        "api-token",
		SelectionKind: SelectionCaret,
		Sensitive:     true,
	})
}

// ClearSelection simulates the owner explicitly cancelling the selection inside the page.
func (p *WritingSamplePage) ClearSelection() {
	p.mu.Lock()
	p.selectionKind = SelectionNone
	p.sensitiveFocused = false
	p.mu.Unlock()
	p.observer.CancelLocalSelection(p.appID)
}

// FocusComposer simulates clicking from the writing WebView into Dorothy's chat box.
// Preserves the local selection reference with ZERO page reads and ZERO screenshots.
func (p *WritingSamplePage) FocusComposer() (*LocalFocusRef, bool) {
	return p.observer.HandleWebViewBlur(p.appID, BlurToHostComposer)
}

// SwitchActiveDocument switches the in-page active document without waking Dorothy.
func (p *WritingSamplePage) SwitchActiveDocument(docID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.docs[docID]; !ok {
		return fmt.Errorf("writing sample: unknown document %q", docID)
	}
	p.activeDocID = docID
	return nil
}

// EditParagraph simulates local human typing/editing inside the writing page.
// Strictly local: advances draft revision monotonically, pushes undo state,
// and causes ZERO page reads, ZERO captures, and ZERO model turns (V4-03).
func (p *WritingSamplePage) EditParagraph(docID, paraID, newText string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if docID == "" {
		docID = p.activeDocID
	}
	doc, ok := p.docs[docID]
	if !ok {
		return "", fmt.Errorf("writing sample: unknown document %q", docID)
	}
	prevText, idx, found := doc.paragraphTextLocked(paraID)
	if !found {
		return "", fmt.Errorf("writing sample: paragraph %q not found in %q", paraID, docID)
	}
	prevRev := strconv.Itoa(doc.draftRevision)
	p.undoStack = append(p.undoStack, writingUndoEntry{
		docID:    docID,
		paraID:   paraID,
		prevText: prevText,
		prevRev:  prevRev,
	})
	doc.paragraphs[idx].Text = newText
	doc.draftRevision++
	doc.dirty = true
	doc.snapshotCurrentLocked()
	p.localEditCount++
	return strconv.Itoa(doc.draftRevision), nil
}

// Undo restores the previous paragraph text from the local undo stack and
// monotonically increments draftRevision so stale pre-edit revisions cannot
// silently collide with post-undo state. Causes ZERO captures/reads/model turns.
func (p *WritingSamplePage) Undo() (docID, paraID, restoredText, newRev string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.undoStack) == 0 {
		return "", "", "", "", false
	}
	top := p.undoStack[len(p.undoStack)-1]
	p.undoStack = p.undoStack[:len(p.undoStack)-1]

	doc, exists := p.docs[top.docID]
	if !exists {
		return "", "", "", "", false
	}
	_, idx, found := doc.paragraphTextLocked(top.paraID)
	if !found {
		return "", "", "", "", false
	}
	doc.paragraphs[idx].Text = top.prevText
	doc.draftRevision++
	doc.dirty = strconv.Itoa(doc.draftRevision) != doc.savedRevision
	doc.snapshotCurrentLocked()
	p.undoCount++
	return top.docID, top.paraID, top.prevText, strconv.Itoa(doc.draftRevision), true
}

// InvalidateAnchor marks the document's selected anchor as removed/replaced.
func (p *WritingSamplePage) InvalidateAnchor(docID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if docID == "" {
		docID = p.activeDocID
	}
	if doc, ok := p.docs[docID]; ok {
		doc.anchorValid = false
	}
}

// SetZoom changes the WebView zoom factor locally with ZERO captures/reads/model turns.
func (p *WritingSamplePage) SetZoom(factor float64) {
	if factor <= 0 {
		factor = 1.0
	}
	p.mu.Lock()
	p.zoomFactor = factor
	p.zoomCount++
	inst := p.instance
	p.mu.Unlock()
	if inst != nil {
		inst.SetZoomFactor(factor)
	}
}

// SetDevicePixelRatio configures simulated HiDPI scale for screenshot geometry tests.
func (p *WritingSamplePage) SetDevicePixelRatio(dpr float64) {
	if dpr <= 0 {
		dpr = 1.0
	}
	p.mu.Lock()
	p.dpr = dpr
	p.mu.Unlock()
}

// SetAuthorizedForWrite toggles whether managed write-back is currently authorized.
func (p *WritingSamplePage) SetAuthorizedForWrite(authorized bool) {
	p.mu.Lock()
	p.authorizedForWrite = authorized
	p.mu.Unlock()
}

// SetWriteCapability updates the simulated write capability (e.g. testing whole-file-only refusal).
func (p *WritingSamplePage) SetWriteCapability(cap CollabWriteCapability) {
	p.mu.Lock()
	p.writeCap = cap
	p.mu.Unlock()
}

// SetServeHistoricalRevSnapshot controls whether context.provide serves historical
// revision snapshots from the local undo history on revision-pinned selection reads.
func (p *WritingSamplePage) SetServeHistoricalRevSnapshot(enable bool) {
	p.mu.Lock()
	p.serveHistoricalRevSnapshot = enable
	p.mu.Unlock()
}

// ParagraphText returns the current text and draft revision of a paragraph.
func (p *WritingSamplePage) ParagraphText(docID, paraID string) (text, draftRev string, dirty bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if docID == "" {
		docID = p.activeDocID
	}
	doc, ok := p.docs[docID]
	if !ok {
		return "", "", false
	}
	t, _, _ := doc.paragraphTextLocked(paraID)
	return t, strconv.Itoa(doc.draftRevision), doc.dirty
}

// Stats returns local fixture counters (provider calls, write calls, local edits, undos, zooms).
func (p *WritingSamplePage) Stats() (providerCalls, writeCalls, localEdits, undos, zooms int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.providerCalls, p.writeCalls, p.localEditCount, p.undoCount, p.zoomCount
}

// Capabilities implements CollabPatchTarget.
func (p *WritingSamplePage) Capabilities() CollabWriteCapability {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writeCap
}

// Authorized implements CollabPatchTarget, verifying live view identity, origin,
// object ownership, and explicit write authorization.
func (p *WritingSamplePage) Authorized(viewID string, navEpoch uint64, origin, objectID string) bool {
	p.mu.Lock()
	auth := p.authorizedForWrite && p.mode == CollabModeWritable
	expectedView := p.viewID
	expectedEpoch := p.navEpoch
	expectedOrigin := p.origin
	_, docExists := p.docs[objectID]
	p.mu.Unlock()

	if !auth || !docExists {
		return false
	}
	if viewID != expectedView || navEpoch != expectedEpoch || origin != expectedOrigin {
		return false
	}
	if b, ok := p.sidebar.BindingForViewID(viewID); !ok || b.Revoked || b.NavEpoch != navEpoch || b.Origin != origin {
		return false
	}
	return true
}

// ApplyScopedPatch implements CollabPatchTarget with atomic revision and anchor checks.
func (p *WritingSamplePage) ApplyScopedPatch(_ context.Context, req CollabPatchRequest) (CollabPatchReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writeCalls++

	if !p.authorizedForWrite || p.mode != CollabModeWritable ||
		req.ViewID != p.viewID || req.NavEpoch != p.navEpoch || req.Origin != p.origin {
		return CollabPatchReceipt{
			Applied:        false,
			ConflictReason: ConflictUnauthorized,
			ErrorMessage:   "当前写作视图未获准写入或视图身份不匹配，已保留主人现稿。",
		}, nil
	}
	doc, ok := p.docs[req.ObjectID]
	if !ok {
		return CollabPatchReceipt{
			Applied:        false,
			ConflictReason: ConflictTargetDrift,
			ErrorMessage:   "目标文档不存在，拒绝写入。",
		}, nil
	}
	curRev := strconv.Itoa(doc.draftRevision)
	anchor := strings.TrimSpace(req.AnchorID)
	if anchor == "" {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			AnchorValid:     false,
			ConflictReason:  ConflictAnchorInvalidated,
			ErrorMessage:    "缺少明确的选区锚点，拒绝回退到实时选区写入，已保留主人现稿。",
		}, nil
	}
	curText, idx, found := doc.paragraphTextLocked(anchor)
	if !doc.anchorValid || !found {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			CurrentText:     curText,
			AnchorValid:     false,
			ConflictReason:  ConflictAnchorInvalidated,
			ErrorMessage:    "原选区段落已移除或替换，已保留主人现稿。",
		}, nil
	}
	if curRev != req.ExpectedRevision {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			CurrentText:     curText,
			AnchorValid:     true,
			ConflictReason:  ConflictRevisionMismatch,
			ErrorMessage:    fmt.Sprintf("草稿版本冲突（预期 %s，当前 %s），已保留主人现稿并展示差异。", req.ExpectedRevision, curRev),
		}, nil
	}

	p.undoStack = append(p.undoStack, writingUndoEntry{
		docID:    doc.id,
		paraID:   anchor,
		prevText: curText,
		prevRev:  curRev,
	})
	doc.paragraphs[idx].Text = req.ProposedText
	doc.draftRevision++
	nextRev := strconv.Itoa(doc.draftRevision)
	doc.snapshotCurrentLocked()

	if req.PersistSave {
		doc.savedRevision = nextRev
		doc.dirty = false
		return CollabPatchReceipt{
			Applied:       true,
			Saved:         true,
			NewRevision:   nextRev,
			SavedRevision: nextRev,
			AnchorValid:   true,
		}, nil
	}
	doc.dirty = true
	return CollabPatchReceipt{
		Applied:     true,
		Saved:       false,
		NewRevision: nextRev,
		AnchorValid: true,
	}, nil
}

func (p *WritingSamplePage) handleContextQuery(_ context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.providerCalls++

	switch req.Kind {
	case ContextQuerySummary:
		reqObj := strings.TrimSpace(req.Object)
		if reqObj != "" && reqObj != p.activeDocID {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		docID := firstNonEmpty(reqObj, p.activeDocID)
		doc, ok := p.docs[docID]
		if !ok {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		if !doc.anchorValid {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		reqSel := strings.TrimSpace(req.Selection)
		if reqSel != "" && reqSel != p.selectedParaID {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		anchor := firstNonEmpty(reqSel, p.selectedParaID)
		if anchor == "" {
			return ContextQueryResponse{Status: "unavailable"}, nil
		}
		curRev := strconv.Itoa(doc.draftRevision)
		return ContextQueryResponse{
			Status:    "ok",
			Object:    doc.id,
			Revision:  fmt.Sprintf("saved:%s|draft:%s", doc.savedRevision, curRev),
			Selection: anchor,
			Dirty:     doc.dirty,
		}, nil

	case ContextQuerySelection:
		// Fail closed on missing frozen object or selection anchor — NEVER fall back to live mutable state.
		docID := strings.TrimSpace(req.Object)
		anchor := strings.TrimSpace(req.Selection)
		if docID == "" || anchor == "" {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		doc, ok := p.docs[docID]
		if !ok || !doc.anchorValid {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		curRev := strconv.Itoa(doc.draftRevision)
		_, requestedRev, _ := parseStructuredRevisionAndTimecode(req.Revision, "")
		if requestedRev != "" && requestedRev != curRev {
			if p.serveHistoricalRevSnapshot {
				if histSnap, ok := doc.revSnapshots[requestedRev]; ok {
					if histText, exists := histSnap[anchor]; exists {
						return ContextQueryResponse{
							Status:    "ok",
							Object:    doc.id,
							Revision:  fmt.Sprintf("saved:%s|draft:%s", doc.savedRevision, requestedRev),
							Selection: anchor,
							Dirty:     doc.dirty,
							Text:      histText,
						}, nil
					}
				}
			}
			return ContextQueryResponse{Status: "stale"}, nil
		}
		txt, _, found := doc.paragraphTextLocked(anchor)
		if !found {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		return ContextQueryResponse{
			Status:    "ok",
			Object:    doc.id,
			Revision:  fmt.Sprintf("saved:%s|draft:%s", doc.savedRevision, curRev),
			Selection: anchor,
			Dirty:     doc.dirty,
			Text:      txt,
		}, nil

	default:
		return ContextQueryResponse{Status: "unsupported"}, nil
	}
}

func (p *WritingSamplePage) handleObserveProbe(script string) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	doc := p.docs[p.activeDocID]
	if doc == nil {
		return nil, errors.New("writing sample: no active document")
	}
	rev := strconv.Itoa(doc.draftRevision)

	switch {
	case strings.HasPrefix(script, observeProbeFocusPrefix):
		if p.sensitiveFocused {
			payload := FocusProbePayload{
				Origin:        p.origin,
				ControlKind:   ControlPassword,
				Role:          "textbox",
				Label:         "Private Token",
				FieldName:     "api_token",
				InputType:     "password",
				Autocomplete:  "current-password",
				NodeID:        "api-token",
				SelectionKind: SelectionCaret,
				Sensitive:     true,
			}
			raw, _ := json.Marshal(payload)
			return string(raw), nil
		}
		txt, idx, found := doc.paragraphTextLocked(p.selectedParaID)
		if !found || !doc.anchorValid {
			payload := FocusProbePayload{
				Origin:      p.origin,
				NodeMissing: true,
			}
			raw, _ := json.Marshal(payload)
			return string(raw), nil
		}
		runes := []rune(txt)
		selectedText := ""
		beforeCtx := ""
		afterCtx := ""
		if p.selectionKind == SelectionRange {
			s := clampInt(p.startOffset, 0, len(runes))
			e := clampInt(p.endOffset, s, len(runes))
			selectedText = string(runes[s:e])
			if idx > 0 {
				beforeCtx = doc.paragraphs[idx-1].Text
			}
			if idx+1 < len(doc.paragraphs) {
				afterCtx = doc.paragraphs[idx+1].Text
			}
		} else if p.selectionKind == SelectionCaret {
			pos := clampInt(p.startOffset, 0, len(runes))
			beforeCtx = string(runes[:pos])
			afterCtx = string(runes[pos:])
		}
		payload := FocusProbePayload{
			Origin:           p.origin,
			ControlKind:      ControlContentEditable,
			Role:             "textbox",
			Label:            "静态写作正文区",
			ObjectID:         doc.id,
			NodeID:           p.selectedParaID,
			NodeFingerprint:  fmt.Sprintf("fp-%s-%s-r%s", doc.id, p.selectedParaID, rev),
			DocumentRevision: rev,
			SelectionKind:    p.selectionKind,
			StartOffset:      p.startOffset,
			EndOffset:        p.endOffset,
			RangeLabel:       p.selectedParaID,
			SelectedText:     selectedText,
			BeforeContext:    beforeCtx,
			AfterContext:     afterCtx,
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	case strings.HasPrefix(script, observeProbeSnapshotPrefix):
		children := make([]RawSnapshotNode, 0, len(doc.paragraphs)+1)
		for _, para := range doc.paragraphs {
			children = append(children, RawSnapshotNode{
				NodeID:   para.ID,
				Role:     "paragraph",
				Tag:      "p",
				Label:    para.ID,
				Text:     para.Text,
				Selected: para.ID == p.selectedParaID && p.selectionKind == SelectionRange,
				Focused:  para.ID == p.selectedParaID && p.selectionKind != SelectionNone,
			})
		}
		children = append(children, RawSnapshotNode{
			NodeID:       "api-token",
			Role:         "textbox",
			Tag:          "input",
			Label:        "Private Token",
			FieldName:    "api_token",
			InputType:    "password",
			Autocomplete: "current-password",
			Text:         "secret-never-export",
			Sensitive:    true,
		})
		payload := SnapshotProbePayload{
			Origin:      p.origin,
			TargetFound: doc.anchorValid,
			Nodes: []RawSnapshotNode{
				{
					NodeID:   "draft-editor",
					Role:     "textbox",
					Tag:      "article",
					Label:    doc.title,
					Children: children,
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	case strings.HasPrefix(script, observeProbeLayoutPrefix):
		payload := LayoutProbePayload{
			Origin:            p.origin,
			ViewportLogicalW:  p.viewportW,
			ViewportLogicalH:  p.viewportH,
			ZoomFactor:        p.zoomFactor,
			DevicePixelRatio:  p.dpr,
			FrameRevision:     fmt.Sprintf("%s-r%s-z%.2f", doc.id, rev, p.zoomFactor),
			TargetFound:       doc.anchorValid,
			TargetLogicalRect: RectF{X: 40, Y: 120, W: 640, H: 96},
			TargetSensitive:   p.sensitiveFocused,
			SensitiveRegions: []SensitiveRegion{
				{
					Kind:            "password",
					Label:           "Private Token",
					LogicalRect:     RectF{X: 40, Y: 520, W: 260, H: 36},
					CanReliablyMask: true,
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	default:
		return "ok", nil
	}
}

func (p *WritingSamplePage) captureSyntheticPNG() ([]byte, error) {
	p.mu.Lock()
	w := int(math.Round(p.viewportW * p.zoomFactor * p.dpr))
	h := int(math.Round(p.viewportH * p.zoomFactor * p.dpr))
	p.mu.Unlock()
	return encodeSyntheticFixturePNG(w, h, color.NRGBA{R: 248, G: 246, B: 242, A: 255})
}

// --- 2. Fixed Video Timeline Sample (P4-03) ---

// TimelineClip represents one clip in the fixed video timeline validation fixture.
type TimelineClip struct {
	ClipID         string `json:"clip_id"`
	Track          string `json:"track"`
	Label          string `json:"label"`
	StartMS        int64  `json:"start_ms"`
	EndMS          int64  `json:"end_ms"`
	FPS            string `json:"fps"`
	TransitionNote string `json:"transition_note,omitempty"`
}

// TimelineNeighborSummary carries a selected clip plus strictly limited adjacent
// clip references (plan/p4-workbench/README.md: "查询片段 ID、时间码和有限的相邻信息").
type TimelineNeighborSummary struct {
	ProjectID    string        `json:"project_id"`
	Revision     string        `json:"revision"`
	PlayheadMS   int64         `json:"playhead_ms"`
	SelectedClip TimelineClip  `json:"selected_clip"`
	PrevClip     *TimelineClip `json:"prev_clip,omitempty"`
	NextClip     *TimelineClip `json:"next_clip,omitempty"`
}

// TimelineSampleOptions configures the fixed Canvas video timeline sample fixture.
// Default mode is CollabModeSampleOnly (read-only/sample-only, no full NLE built).
type TimelineSampleOptions struct {
	AppID               string
	Title               string
	Origin              string
	Mode                CollabCapabilityMode
	WriteCapability     CollabWriteCapability
	EnableAppContext    bool
	EnableTimecodeTool  bool
	AuthorizedForWrite  bool
	MotionAudioVerified bool
	DevicePixelRatio    float64
	InitialZoom         float64
}

type timelineUndoEntry struct {
	clipID   string
	prevNote string
	prevRev  int
}

// TimelineSamplePage models a fixed custom-drawn Canvas video timeline sample
// mounted in Dorothy's side WebView container for P4-03 / V4-03 verification.
type TimelineSamplePage struct {
	mu sync.Mutex

	appID               string
	title               string
	origin              string
	mode                CollabCapabilityMode
	writeCap            CollabWriteCapability
	appContextEnabled   bool
	timecodeToolEnabled bool
	authorizedForWrite  bool
	motionAudioVerified bool

	sidebar  *SidebarManager
	observer *WebViewObserver
	tsBridge *TSBridgeHost

	viewID             string
	navEpoch           uint64
	instance           *FakeWebViewInstance
	projectID          string
	savedRev           string
	draftRev           int
	clips              []TimelineClip
	undoStack          []timelineUndoEntry
	selectedID         string
	playheadMS         int64
	selectionGen       uint64
	pinnedSelectionGen uint64

	zoomFactor float64
	dpr        float64
	viewportW  float64
	viewportH  float64

	providerCalls  int
	toolCalls      int
	writeCalls     int
	localEditCount int
	undoCount      int
	zoomCount      int
}

// RenderTimelineSampleHTML renders a deterministic static Canvas timeline fixture.
func RenderTimelineSampleHTML(projectTitle string, clips []TimelineClip) string {
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(projectTitle))
	b.WriteString("</title></head><body data-surface=\"video-timeline-sample\" data-full-editor=\"false\">")
	b.WriteString("<main role=\"main\"><h1>")
	b.WriteString(html.EscapeString(projectTitle))
	b.WriteString("</h1><section id=\"preview-stage\"><canvas id=\"preview-canvas\" width=\"640\" height=\"280\"></canvas></section>")
	fmt.Fprintf(&b, "<section id=\"timeline-stage\" data-clip-count=\"%d\"><canvas id=\"timeline-canvas\" width=\"760\" height=\"180\"></canvas></section>", len(clips))
	b.WriteString("</main></body></html>")
	return b.String()
}

// DefaultTimelineSampleClips returns a deterministic 4-clip video timeline fixture.
func DefaultTimelineSampleClips() []TimelineClip {
	return []TimelineClip{
		{ClipID: "clip-01", Track: "V1", Label: "开场片头", StartMS: 0, EndMS: 5000, FPS: "30", TransitionNote: "淡入 300ms"},
		{ClipID: "clip-02", Track: "V1", Label: "主采访片段", StartMS: 5000, EndMS: 18500, FPS: "30", TransitionNote: "硬切"},
		{ClipID: "clip-03", Track: "V1", Label: "产品演示 B-Roll", StartMS: 18500, EndMS: 24000, FPS: "30", TransitionNote: "叠化转场 500ms"},
		{ClipID: "clip-04", Track: "V1", Label: "结尾落版", StartMS: 24000, EndMS: 30000, FPS: "30", TransitionNote: "淡出 400ms"},
	}
}

// MountTimelineSamplePage mounts the fixed Canvas video timeline fixture into SidebarManager.
func MountTimelineSamplePage(
	sidebar *SidebarManager,
	tsBridge *TSBridgeHost,
	proj ViewSnapshotProjection,
	opts TimelineSampleOptions,
) (*TimelineSamplePage, *SideAppSnapshot, error) {
	if sidebar == nil {
		return nil, nil, errors.New("timeline sample: sidebar manager is required")
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = "p403-timeline-sample"
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "视频时间线样例（Canvas）"
	}
	origin := strings.TrimSpace(opts.Origin)
	if origin == "" {
		origin = "https://timeline-sample.local.invalid"
	}
	mode := opts.Mode
	if mode == "" {
		mode = CollabModeSampleOnly
	}
	writeCap := opts.WriteCapability
	if writeCap == "" {
		if mode == CollabModeWritable {
			writeCap = WriteCapScopedRevisionPatch
		} else {
			writeCap = WriteCapNone
		}
	}
	dpr := opts.DevicePixelRatio
	if dpr <= 0 {
		dpr = 1.0
	}
	zoom := opts.InitialZoom
	if zoom <= 0 {
		zoom = 1.0
	}

	clips := DefaultTimelineSampleClips()
	tPage := &TimelineSamplePage{
		appID:               appID,
		title:               title,
		origin:              origin,
		mode:                mode,
		writeCap:            writeCap,
		appContextEnabled:   opts.EnableAppContext,
		timecodeToolEnabled: opts.EnableTimecodeTool,
		authorizedForWrite:  opts.AuthorizedForWrite,
		motionAudioVerified: opts.MotionAudioVerified,
		sidebar:             sidebar,
		observer:            sidebar.Observer(),
		tsBridge:            tsBridge,
		projectID:           "timeline:demo-cut-01",
		savedRev:            "3",
		draftRev:            3,
		clips:               clips,
		selectedID:          "clip-03",
		playheadMS:          19250,
		zoomFactor:          zoom,
		dpr:                 dpr,
		viewportW:           800,
		viewportH:           540,
	}

	staticHTML := RenderTimelineSampleHTML("演示剪辑工程 · 固定样例", clips)
	snap, err := sidebar.OpenExternalApp(SideAppDescriptor{
		AppID:    appID,
		Title:    title,
		Subtitle: "P4-03 固定视频时间线样例（仅样例/非完整剪辑器）",
		Origin:   origin,
		ReadOnly: mode != CollabModeWritable,
		AllowedActions: map[ViewAction]bool{
			ViewActionSelectObject: true,
			ViewActionAttachDraft:  true,
		},
		GrantedObjects: map[string]bool{
			tPage.projectID: true,
		},
		CustomHTML: staticHTML,
	}, proj, false)
	if err != nil {
		return nil, nil, err
	}

	binding, ok := sidebar.BindingFor(appID)
	if !ok {
		return nil, nil, ErrViewNotFound
	}
	tPage.viewID = binding.ViewID
	tPage.navEpoch = binding.NavEpoch

	if inst := findFakeWebViewForViewID(sidebar, binding.ViewID); inst != nil {
		tPage.instance = inst
		inst.SetZoomFactor(zoom)
		inst.SetEvalHandler(tPage.handleObserveProbe)
		inst.SetCaptureHandler(tPage.captureSyntheticCanvasPNG)
	}

	if opts.EnableAppContext && tsBridge != nil {
		if err := tsBridge.ConfigureViewGrant(TSBridgeGrant{
			ViewID:  binding.ViewID,
			Origin:  binding.Origin,
			Enabled: true,
			AllowedMethods: map[BridgeMethod]bool{
				BridgeMethodContextProvide: true,
				BridgeMethodUIGetTheme:     true,
			},
			AllowedObjects: map[string]bool{
				tPage.projectID: true,
			},
			Timeout: 500 * time.Millisecond,
		}); err != nil {
			sidebar.CloseApp(appID)
			return nil, nil, err
		}
		if _, err := tsBridge.RegisterContextProvider(binding.ViewID, binding.NavEpoch, binding.Origin, binding.ChannelToken, tPage.handleContextQuery); err != nil {
			sidebar.CloseApp(appID)
			return nil, nil, err
		}
	}

	return tPage, snap, nil
}

func (t *TimelineSamplePage) AppID() string     { return t.appID }
func (t *TimelineSamplePage) ViewID() string    { return t.viewID }
func (t *TimelineSamplePage) Origin() string    { return t.origin }
func (t *TimelineSamplePage) ProjectID() string { return t.projectID }
func (t *TimelineSamplePage) WebView() *FakeWebViewInstance {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.instance
}

// Capability returns the explicit P4-03 capability boundary record for this timeline sample.
func (t *TimelineSamplePage) Capability() CollabSurfaceCapability {
	t.mu.Lock()
	defer t.mu.Unlock()

	ops := []string{"canvas_visual_layout_crop_if_vision"}
	lims := []string{"fixed_offline_timeline_sample_real_nle_pending_live_test", "no_full_nle_editor_built"}
	if t.appContextEnabled {
		ops = append(ops, "optional_app_context_clip_and_timecode_ref", "limited_adjacent_clip_summary")
	}
	if t.timecodeToolEnabled {
		ops = append(ops, "authorized_readonly_timecode_tool")
	}
	if !t.appContextEnabled && !t.timecodeToolEnabled {
		lims = append(lims, "no_verified_timecode_source_never_guesses_exact_timecode_or_frame")
	}
	if !t.motionAudioVerified {
		lims = append(lims, "no_motion_or_audio_stream_analysis")
	}
	if t.mode == CollabModeWritable && t.writeCap == WriteCapScopedRevisionPatch && t.authorizedForWrite {
		ops = append(ops, "scoped_revision_checked_marker_note_patch")
	} else {
		lims = append(lims, "sample_only_or_readonly_no_timeline_mutation")
	}
	return CollabSurfaceCapability{
		Surface:             SurfaceVideoTimeline,
		AppID:               t.appID,
		Title:               t.title,
		Origin:              t.origin,
		Mode:                t.mode,
		WriteCapability:     t.writeCap,
		ObservationPrimary:  "optional_app_context_or_timecode_tool",
		AppContextEnabled:   t.appContextEnabled,
		TimecodeToolEnabled: t.timecodeToolEnabled,
		FullEditorBuilt:     false,
		AllowedOperations:   ops,
		Limitations:         lims,
	}
}

// SelectClip selects a clip and moves the playhead locally on the Canvas timeline.
// Records lightweight local focus ref only (ZERO reads, ZERO captures, ZERO model turns).
func (t *TimelineSamplePage) SelectClip(clipID string, playheadMS int64) (*LocalFocusRef, error) {
	t.mu.Lock()
	clip, _, ok := t.findClipLocked(clipID)
	if !ok {
		t.mu.Unlock()
		return nil, fmt.Errorf("timeline sample: clip %q not found", clipID)
	}
	if playheadMS < clip.StartMS || playheadMS > clip.EndMS {
		playheadMS = clip.StartMS
	}
	t.selectedID = clip.ClipID
	t.playheadMS = playheadMS
	t.selectionGen++
	t.pinnedSelectionGen = t.selectionGen
	projID := t.projectID
	rev := strconv.Itoa(t.draftRev)
	t.mu.Unlock()

	return t.observer.RecordLocalFocus(t.appID, LocalFocusInput{
		ControlKind:      ControlCanvas,
		Role:             "canvas",
		Label:            "视频时间线画布",
		ObjectID:         projID,
		NodeID:           "timeline-canvas",
		NodeFingerprint:  fmt.Sprintf("fp-canvas-%s-r%s", projID, rev),
		DocumentRevision: rev,
		SelectionKind:    SelectionObject,
		RangeLabel:       clip.ClipID,
	})
}

// ScrubPlayhead moves the playhead locally (strictly local: ZERO reads/captures/model turns).
func (t *TimelineSamplePage) ScrubPlayhead(playheadMS int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if playheadMS < 0 {
		playheadMS = 0
	}
	t.playheadMS = playheadMS
	t.selectionGen++
	for _, c := range t.clips {
		if playheadMS >= c.StartMS && playheadMS <= c.EndMS {
			t.selectedID = c.ClipID
			break
		}
	}
	t.localEditCount++
}

// FocusComposer moves focus from the Canvas timeline to the chat composer (0 captures/reads).
func (t *TimelineSamplePage) FocusComposer() (*LocalFocusRef, bool) {
	return t.observer.HandleWebViewBlur(t.appID, BlurToHostComposer)
}

// ClearSelection clears the active clip selection inside the timeline sample.
func (t *TimelineSamplePage) ClearSelection() {
	t.mu.Lock()
	t.selectedID = ""
	t.selectionGen++
	t.mu.Unlock()
	t.observer.CancelLocalSelection(t.appID)
}

// SetZoom changes the timeline zoom factor locally (ZERO captures/reads/model turns).
func (t *TimelineSamplePage) SetZoom(factor float64) {
	if factor <= 0 {
		factor = 1.0
	}
	t.mu.Lock()
	t.zoomFactor = factor
	t.zoomCount++
	inst := t.instance
	t.mu.Unlock()
	if inst != nil {
		inst.SetZoomFactor(factor)
	}
}

// EditClipNote edits a clip's local transition note (ZERO captures/reads/model turns).
func (t *TimelineSamplePage) EditClipNote(clipID, newNote string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	clip, idx, ok := t.findClipLocked(clipID)
	if !ok {
		return "", fmt.Errorf("timeline sample: clip %q not found", clipID)
	}
	t.undoStack = append(t.undoStack, timelineUndoEntry{
		clipID:   clip.ClipID,
		prevNote: clip.TransitionNote,
		prevRev:  t.draftRev,
	})
	t.clips[idx].TransitionNote = newNote
	t.draftRev++
	t.localEditCount++
	return strconv.Itoa(t.draftRev), nil
}

// Undo restores the last clip note edit locally and monotonically increments revision.
func (t *TimelineSamplePage) Undo() (clipID, restoredNote, newRev string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.undoStack) == 0 {
		return "", "", "", false
	}
	top := t.undoStack[len(t.undoStack)-1]
	t.undoStack = t.undoStack[:len(t.undoStack)-1]
	_, idx, found := t.findClipLocked(top.clipID)
	if !found {
		return "", "", "", false
	}
	t.clips[idx].TransitionNote = top.prevNote
	t.draftRev++
	t.undoCount++
	return top.clipID, top.prevNote, strconv.Itoa(t.draftRev), true
}

// ClipNote returns a clip's current transition note and project draft revision.
func (t *TimelineSamplePage) ClipNote(clipID string) (note, draftRev string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	clip, _, ok := t.findClipLocked(clipID)
	if !ok {
		return "", strconv.Itoa(t.draftRev)
	}
	return clip.TransitionNote, strconv.Itoa(t.draftRev)
}

// Stats returns local timeline fixture counters.
func (t *TimelineSamplePage) Stats() (providerCalls, toolCalls, writeCalls, localEdits, undos, zooms int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.providerCalls, t.toolCalls, t.writeCalls, t.localEditCount, t.undoCount, t.zoomCount
}

// TimecodeTool returns an authorized read-only TimecodeToolFunc bound to this
// timeline sample. Fails closed on view/origin/object mismatch, revoked view
// binding, cleared selection, or un-refocused playhead scrub drift.
func (t *TimelineSamplePage) TimecodeTool() TimecodeToolFunc {
	return func(_ context.Context, req TimecodeQueryRequest) (TimelineTimecodeInfo, error) {
		t.mu.Lock()
		t.toolCalls++
		enabled := t.timecodeToolEnabled
		expectedView := t.viewID
		expectedEpoch := t.navEpoch
		expectedOrigin := t.origin
		projID := t.projectID
		appID := t.appID
		selID := t.selectedID
		playhead := t.playheadMS
		selGen := t.selectionGen
		pinnedGen := t.pinnedSelectionGen
		motionVerified := t.motionAudioVerified
		clip, _, found := t.findClipLocked(selID)
		t.mu.Unlock()

		if !enabled {
			return TimelineTimecodeInfo{}, ErrTimelineTimecodeUnavailable
		}
		if req.ObjectID != "" && req.ObjectID != projID {
			return TimelineTimecodeInfo{}, ErrViewObjectForbidden
		}
		if req.ViewID != "" && req.ViewID != expectedView {
			return TimelineTimecodeInfo{}, ErrViewChannelRevoked
		}
		if req.Origin != "" && req.Origin != expectedOrigin {
			return TimelineTimecodeInfo{}, ErrViewOriginMismatch
		}
		if b, ok := t.sidebar.BindingForViewID(expectedView); !ok || b.Revoked || b.NavEpoch != expectedEpoch || b.Origin != expectedOrigin {
			return TimelineTimecodeInfo{}, ErrViewChannelRevoked
		}
		// Fail closed if playhead scrubbed after last pinned selection or diverged from LocalFocusRef.
		if !found || selID == "" || selGen != pinnedGen {
			return TimelineTimecodeInfo{}, ErrTimelineTimecodeUnavailable
		}
		if localRef, ok := t.observer.LocalFocusFor(appID); ok && localRef.RangeLabel != "" && localRef.RangeLabel != selID {
			return TimelineTimecodeInfo{}, ErrTimelineTimecodeUnavailable
		}
		return TimelineTimecodeInfo{
			PlayheadMS:            playhead,
			RangeStartMS:          clip.StartMS,
			RangeEndMS:            clip.EndMS,
			ClipID:                clip.ClipID,
			FPS:                   clip.FPS,
			Source:                "tool",
			ExactTimecodeVerified: true,
			MotionAudioVerified:   motionVerified,
		}, nil
	}
}

// Capabilities implements CollabPatchTarget (defaults to WriteCapNone / sample-only).
func (t *TimelineSamplePage) Capabilities() CollabWriteCapability {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writeCap
}

// Authorized implements CollabPatchTarget.
func (t *TimelineSamplePage) Authorized(viewID string, navEpoch uint64, origin, objectID string) bool {
	t.mu.Lock()
	auth := t.authorizedForWrite && t.mode == CollabModeWritable
	expectedView := t.viewID
	expectedEpoch := t.navEpoch
	expectedOrigin := t.origin
	projID := t.projectID
	t.mu.Unlock()

	if !auth || objectID != projID {
		return false
	}
	if viewID != expectedView || navEpoch != expectedEpoch || origin != expectedOrigin {
		return false
	}
	if b, ok := t.sidebar.BindingForViewID(viewID); !ok || b.Revoked || b.NavEpoch != navEpoch || b.Origin != origin {
		return false
	}
	return true
}

// ApplyScopedPatch implements CollabPatchTarget for optional scoped marker/note updates.
func (t *TimelineSamplePage) ApplyScopedPatch(_ context.Context, req CollabPatchRequest) (CollabPatchReceipt, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeCalls++

	if !t.authorizedForWrite || t.mode != CollabModeWritable ||
		req.ViewID != t.viewID || req.NavEpoch != t.navEpoch || req.Origin != t.origin {
		return CollabPatchReceipt{
			Applied:        false,
			ConflictReason: ConflictUnauthorized,
			ErrorMessage:   "时间线样例未获准写入或视图身份不匹配，已保留原状态。",
		}, nil
	}
	if req.ObjectID != t.projectID {
		return CollabPatchReceipt{
			Applied:        false,
			ConflictReason: ConflictTargetDrift,
		}, nil
	}
	curRev := strconv.Itoa(t.draftRev)
	clipID, _, _, anchorOK := parseTimelineSelectionAnchor(req.AnchorID)
	if !anchorOK {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			AnchorValid:     false,
			ConflictReason:  ConflictAnchorInvalidated,
			ErrorMessage:    "缺少或无法解析时间线片段锚点，拒绝回退到实时选区。",
		}, nil
	}
	clip, idx, ok := t.findClipLocked(clipID)
	if !ok {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			AnchorValid:     false,
			ConflictReason:  ConflictAnchorInvalidated,
		}, nil
	}
	if curRev != req.ExpectedRevision {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: curRev,
			CurrentText:     clip.TransitionNote,
			AnchorValid:     true,
			ConflictReason:  ConflictRevisionMismatch,
		}, nil
	}
	t.undoStack = append(t.undoStack, timelineUndoEntry{
		clipID:   clip.ClipID,
		prevNote: clip.TransitionNote,
		prevRev:  t.draftRev,
	})
	t.clips[idx].TransitionNote = req.ProposedText
	t.draftRev++
	nextRev := strconv.Itoa(t.draftRev)
	return CollabPatchReceipt{
		Applied:     true,
		Saved:       false,
		NewRevision: nextRev,
		AnchorValid: true,
	}, nil
}

func (t *TimelineSamplePage) findClipLocked(clipID string) (TimelineClip, int, bool) {
	for i, c := range t.clips {
		if c.ClipID == clipID {
			return c, i, true
		}
	}
	return TimelineClip{}, -1, false
}

func (t *TimelineSamplePage) buildNeighborSummaryLocked(clipID string, playheadMS int64) (TimelineNeighborSummary, bool) {
	clip, idx, ok := t.findClipLocked(clipID)
	if !ok {
		return TimelineNeighborSummary{}, false
	}
	summary := TimelineNeighborSummary{
		ProjectID:    t.projectID,
		Revision:     strconv.Itoa(t.draftRev),
		PlayheadMS:   playheadMS,
		SelectedClip: clip,
	}
	if idx > 0 {
		prev := t.clips[idx-1]
		summary.PrevClip = &prev
	}
	if idx+1 < len(t.clips) {
		next := t.clips[idx+1]
		summary.NextClip = &next
	}
	return summary, true
}

func parseTimelineSelectionAnchor(raw string) (clipID string, playheadMS int64, hasPlayhead bool, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, false, false
	}
	if strings.HasPrefix(s, "clip-") {
		return s, 0, false, true
	}
	if strings.HasPrefix(s, "{") {
		var parsed struct {
			ClipID     string `json:"clip_id"`
			PlayheadMS *int64 `json:"playhead_ms"`
		}
		if json.Unmarshal([]byte(s), &parsed) == nil {
			cid := strings.TrimSpace(parsed.ClipID)
			if cid != "" {
				if parsed.PlayheadMS != nil {
					return cid, *parsed.PlayheadMS, true, true
				}
				return cid, 0, false, true
			}
		}
	}
	return "", 0, false, false
}

func marshalTimelineSelectionPayload(clip TimelineClip, playheadMS int64, motionAudioVerified bool) string {
	b, _ := json.Marshal(struct {
		PlayheadMS          int64  `json:"playhead_ms"`
		RangeStartMS        int64  `json:"range_start_ms"`
		RangeEndMS          int64  `json:"range_end_ms"`
		ClipID              string `json:"clip_id"`
		FPS                 string `json:"fps"`
		MotionAudioVerified bool   `json:"motion_audio_verified"`
	}{
		PlayheadMS:          playheadMS,
		RangeStartMS:        clip.StartMS,
		RangeEndMS:          clip.EndMS,
		ClipID:              clip.ClipID,
		FPS:                 clip.FPS,
		MotionAudioVerified: motionAudioVerified,
	})
	return string(b)
}

func (t *TimelineSamplePage) handleContextQuery(_ context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.providerCalls++

	curRev := strconv.Itoa(t.draftRev)
	revMeta := fmt.Sprintf("saved:%s|draft:%s", t.savedRev, curRev)

	switch req.Kind {
	case ContextQuerySummary:
		if req.Object != "" && req.Object != t.projectID {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		if reqSel := strings.TrimSpace(req.Selection); reqSel != "" {
			reqClipID, _, _, ok := parseTimelineSelectionAnchor(reqSel)
			if !ok || reqClipID != t.selectedID {
				return ContextQueryResponse{Status: "stale"}, nil
			}
		}
		clip, _, ok := t.findClipLocked(t.selectedID)
		if !ok {
			return ContextQueryResponse{Status: "unavailable"}, nil
		}
		tcPayload := marshalTimelineSelectionPayload(clip, t.playheadMS, t.motionAudioVerified)
		return ContextQueryResponse{
			Status:    "ok",
			Object:    t.projectID,
			Revision:  revMeta,
			Selection: tcPayload,
			Dirty:     curRev != t.savedRev,
		}, nil

	case ContextQuerySelection:
		// Fail closed on missing/mismatched frozen object or unparseable selection anchor —
		// NEVER silently fall back to live mutable t.selectedID or t.playheadMS.
		if strings.TrimSpace(req.Object) != t.projectID {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		reqClipID, reqPlayheadMS, hasPlayhead, ok := parseTimelineSelectionAnchor(req.Selection)
		if !ok {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		_, requestedRev, _ := parseStructuredRevisionAndTimecode(req.Revision, "")
		if requestedRev != "" && requestedRev != curRev {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		clip, _, found := t.findClipLocked(reqClipID)
		if !found {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		frozenPlayhead := clip.StartMS
		if hasPlayhead {
			frozenPlayhead = reqPlayheadMS
		}
		summary, ok := t.buildNeighborSummaryLocked(clip.ClipID, frozenPlayhead)
		if !ok {
			return ContextQueryResponse{Status: "stale"}, nil
		}
		encoded, _ := json.Marshal(summary)
		tcPayload := marshalTimelineSelectionPayload(clip, frozenPlayhead, t.motionAudioVerified)
		return ContextQueryResponse{
			Status:    "ok",
			Object:    t.projectID,
			Revision:  revMeta,
			Selection: tcPayload,
			Dirty:     curRev != t.savedRev,
			Text:      string(encoded),
		}, nil

	default:
		return ContextQueryResponse{Status: "unsupported"}, nil
	}
}

func (t *TimelineSamplePage) handleObserveProbe(script string) (any, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rev := strconv.Itoa(t.draftRev)

	switch {
	case strings.HasPrefix(script, observeProbeFocusPrefix):
		// Custom-drawn Canvas exposes NO DOM text selection or reliable timecode in generic DOM probe!
		selKind := SelectionObject
		if t.selectedID == "" {
			selKind = SelectionNone
		}
		payload := FocusProbePayload{
			Origin:           t.origin,
			ControlKind:      ControlCanvas,
			Role:             "canvas",
			Label:            "视频时间线画布",
			ObjectID:         t.projectID,
			NodeID:           "timeline-canvas",
			NodeFingerprint:  fmt.Sprintf("fp-canvas-%s-r%s", t.projectID, rev),
			DocumentRevision: rev,
			SelectionKind:    selKind,
			RangeLabel:       t.selectedID,
			SelectedText:     "", // Canvas has no accessible DOM text selection
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	case strings.HasPrefix(script, observeProbeSnapshotPrefix):
		payload := SnapshotProbePayload{
			Origin:      t.origin,
			TargetFound: true,
			Nodes: []RawSnapshotNode{
				{
					NodeID: "timeline-stage",
					Role:   "region",
					Tag:    "section",
					Label:  "视频时间线样例",
					Children: []RawSnapshotNode{
						{
							NodeID:  "timeline-canvas",
							Role:    "canvas",
							Tag:     "canvas",
							Label:   "时间线自绘画布（无语义时间码文本）",
							Focused: true,
						},
					},
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	case strings.HasPrefix(script, observeProbeLayoutPrefix):
		// Canvas timeline element occupies a bounded CSS logical rect inside the viewport.
		payload := LayoutProbePayload{
			Origin:            t.origin,
			ViewportLogicalW:  t.viewportW,
			ViewportLogicalH:  t.viewportH,
			ZoomFactor:        t.zoomFactor,
			DevicePixelRatio:  t.dpr,
			FrameRevision:     fmt.Sprintf("%s-r%s-ph%d-z%.2f", t.projectID, rev, t.playheadMS, t.zoomFactor),
			DynamicContent:    false,
			TargetFound:       true,
			TargetLogicalRect: RectF{X: 20, Y: 320, W: 760, H: 180},
		}
		raw, _ := json.Marshal(payload)
		return string(raw), nil

	default:
		return "ok", nil
	}
}

func (t *TimelineSamplePage) captureSyntheticCanvasPNG() ([]byte, error) {
	t.mu.Lock()
	w := int(math.Round(t.viewportW * t.zoomFactor * t.dpr))
	h := int(math.Round(t.viewportH * t.zoomFactor * t.dpr))
	t.mu.Unlock()
	return encodeSyntheticFixturePNG(w, h, color.NRGBA{R: 34, G: 38, B: 46, A: 255})
}

// --- Shared fixture helpers ---

func findFakeWebViewForViewID(sidebar *SidebarManager, viewID string) *FakeWebViewInstance {
	if sidebar == nil {
		return nil
	}
	sidebar.mu.Lock()
	panel := sidebar.findPanelByViewIDLocked(viewID)
	var inst WebViewInstance
	if panel != nil {
		inst = panel.instance
	}
	sidebar.mu.Unlock()
	fi, _ := inst.(*FakeWebViewInstance)
	return fi
}

func encodeSyntheticFixturePNG(w, h int, fill color.NRGBA) ([]byte, error) {
	if w < 16 {
		w = 16
	}
	if h < 16 {
		h = 16
	}
	// Cap synthetic test image dimensions so zoom/HiDPI tests stay fast while preserving exact scale ratio.
	if w > 3200 {
		w = 3200
	}
	if h > 2400 {
		h = 2400
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
