package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
)

// KanbanDeliverablesController layers P4-01 real diff, verification check, and
// deliverable inspection directly onto Dorothy's existing P2-16 KanbanApp side
// WebView without spawning a second app or re-executing tasks (Issue #32, D149, V4-01).
type KanbanDeliverablesController struct {
	kanban           *KanbanApp
	provider         WorkCopyDeliverableProvider
	launcher         ExternalToolLauncher
	preferredToolID  string
	largeFileThresh  int64
	defaultSliceSize int64
	nowFn            func() time.Time

	seq atomic.Uint64

	writeMu          sync.Mutex
	mu               sync.RWMutex
	cacheByTask      map[string]*TaskDeliverableSnapshot // key: taskID
	cacheByVersion   map[string]*TaskDeliverableSnapshot // key: taskID#vN
	diffSessions     map[string]*OpenDiffSession         // key: diffSessionID
	diffSessionOrder []string                            // preserves open order
	frozenDiffRefs   map[string]*DeliverableDiffRef      // key: requestID
	releasedDiffRefs map[string]bool                     // key: requestID
	conflicts        map[string]*DiffWriteConflict       // key: conflictID
	followUps        []DiffFollowUpResult                // audit trail of anchored follow-ups
	nav              DeliverablesNavigationState         // return positions, narrow mode, focus
	trace            []UIInteractionTraceEntry           // narrow/keyboard/focus log
	metrics          DeliverablesMetrics                 // deterministic verification counters
	darkTheme        bool                                // tracks current render theme
	lastRenderHTML   string                              // most recently rendered offline HTML
}

// NewKanbanDeliverables creates a P4-01 KanbanDeliverablesController attached to
// an existing P2-16 KanbanApp, reusing its exact side WebView container.
func NewKanbanDeliverables(kanban *KanbanApp, opts KanbanDeliverablesOptions) (*KanbanDeliverablesController, error) {
	if kanban == nil {
		return nil, errors.New("kanban deliverables: kanban app is required")
	}
	launcher := opts.ToolLauncher
	if launcher == nil {
		launcher = &DefaultExternalToolLauncher{DisableExec: true}
	}
	prefTool := strings.TrimSpace(opts.PreferredToolID)
	if prefTool == "" {
		prefTool = "vscode"
	}
	largeThresh := opts.LargeFileThresholdBytes
	if largeThresh <= 0 {
		largeThresh = DefaultLargeFileThresholdBytes
	}
	sliceBytes := opts.DefaultSliceBytes
	if sliceBytes <= 0 {
		sliceBytes = DefaultFileSliceBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = kanban.now
	}

	ctrl := &KanbanDeliverablesController{
		kanban:           kanban,
		provider:         opts.Provider,
		launcher:         launcher,
		preferredToolID:  prefTool,
		largeFileThresh:  largeThresh,
		defaultSliceSize: sliceBytes,
		nowFn:            nowFn,
		cacheByTask:      make(map[string]*TaskDeliverableSnapshot),
		cacheByVersion:   make(map[string]*TaskDeliverableSnapshot),
		diffSessions:     make(map[string]*OpenDiffSession),
		frozenDiffRefs:   make(map[string]*DeliverableDiffRef),
		releasedDiffRefs: make(map[string]bool),
		conflicts:        make(map[string]*DiffWriteConflict),
		nav: DeliverablesNavigationState{
			SubView:        "cards",
			ActiveTab:      "summary",
			ViewportWidth:  p401WideWidthPx,
			ViewportHeight: p401DefaultHeightPx,
			NarrowMode:     false,
		},
	}

	kanban.sidebar.AddLifecycleListener(func(event, viewID, appID string, _ uint64) {
		ctrl.handleSidebarLifecycle(event, viewID, appID)
	})
	kanban.AttachDeliverables(ctrl)

	return ctrl, nil
}

// IsDeliverablesSubViewActive reports whether the Kanban side WebView is
// currently showing the P4-01 deliverables/diff sub-view rather than cards.
func (d *KanbanDeliverablesController) IsDeliverablesSubViewActive() bool {
	if d == nil {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.nav.SubView == "deliverables" && d.nav.ActiveTaskID != ""
}

// ActiveDiffSessionID returns the currently displayed diff session ID, if any.
func (d *KanbanDeliverablesController) ActiveDiffSessionID() string {
	if d == nil {
		return ""
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.nav.ActiveDiffSessionID
}

// InvalidateTaskCache removes cached deliverable snapshots for taskID so the
// next OpenTaskDeliverables reads fresh persisted artifacts from the provider.
func (d *KanbanDeliverablesController) InvalidateTaskCache(taskID string) {
	if d == nil {
		return
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return
	}
	d.mu.Lock()
	delete(d.cacheByTask, id)
	prefix := id + "#v"
	for k := range d.cacheByVersion {
		if strings.HasPrefix(k, prefix) {
			delete(d.cacheByVersion, k)
		}
	}
	d.mu.Unlock()
}

// SetProvider wires or replaces the P3-04 WorkCopyDeliverableProvider at runtime.
func (d *KanbanDeliverablesController) SetProvider(provider WorkCopyDeliverableProvider) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.provider = provider
	d.mu.Unlock()
}

func (d *KanbanDeliverablesController) getProvider() WorkCopyDeliverableProvider {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.provider
}

func isDeliverablesAction(action string) bool {
	switch strings.TrimSpace(action) {
	case "open_deliverables",
		"open_diff",
		"read_file_slice",
		"read_diff_slice",
		"open_external_tool",
		"append_followup",
		"takeover_diff_segment",
		"direct_diff_message",
		"check_freshness",
		"writeback_diff",
		"relocate_latest",
		"switch_tab",
		"back_to_cards",
		"back_to_chat":
		return true
	default:
		return false
	}
}

func (d *KanbanDeliverablesController) now() time.Time {
	if d.nowFn != nil {
		return d.nowFn()
	}
	return time.Now()
}

func (d *KanbanDeliverablesController) handleSidebarLifecycle(event, viewID, appID string) {
	if appID != d.kanban.appID {
		return
	}
	switch event {
	case "close", "closed", "crash", "render_process_gone", "origin_changed", "refresh", "navigate":
		d.mu.Lock()
		for _, ref := range d.frozenDiffRefs {
			if ref.ViewID == viewID && viewID != "" {
				ref.Invalidated = true
				ref.InvalidatedNote = "kanban_" + event
			}
		}
		if event == "close" || event == "closed" {
			d.nav.NarrowShowingSide = false
		}
		d.mu.Unlock()
	}
}

// OpenTaskDeliverables reuses the Kanban side WebView to display real deliverables
// for taskID (target, actual base, file diffs, failed checks, artifact locations)
// while saving both chat and Kanban card return positions.
// If cached/bound deliverables already exist for (taskID, artifactVersion) and
// forceReload is false, it reads directly from cache with zero re-execution (V4-01).
func (d *KanbanDeliverablesController) OpenTaskDeliverables(
	ctx context.Context,
	taskID string,
	artifactVersion int,
	forceReload bool,
) (*TaskDeliverableSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, ErrDeliverableTaskNotFound
	}

	// Ensure Kanban side WebView is open (reusing the exact same KanbanAppID).
	if _, ok := d.kanban.sidebar.BindingFor(d.kanban.appID); !ok {
		d.kanban.mu.RLock()
		dark := d.kanban.darkTheme
		d.kanban.mu.RUnlock()
		if _, err := d.kanban.Open(ctx, dark); err != nil {
			return nil, err
		}
	}

	card, ok := d.kanban.Card(id)
	if !ok {
		if d.kanban.gateway != nil {
			if _, err := d.kanban.SyncFromCore(ctx); err == nil {
				card, ok = d.kanban.Card(id)
			}
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrDeliverableTaskNotFound, id)
		}
	}

	// Save current Kanban card return position before switching into deliverables sub-view.
	d.captureKanbanReturnState(id)

	// Check cache first so reopening Kanban never re-executes work or re-scans unnecessarily (V4-01).
	if !forceReload {
		d.mu.Lock()
		var cached *TaskDeliverableSnapshot
		if artifactVersion > 0 {
			cached = d.cacheByVersion[deliverableVersionKey(id, artifactVersion)]
		} else {
			cached = d.cacheByTask[id]
		}
		if cached != nil {
			d.metrics.CacheHits++
			cp := cloneTaskDeliverableSnapshot(*cached)
			cp.FromCache = true
			cp.ExecutionTriggered = false
			// Refresh live task status/controller metadata from KanbanCard without touching versioned diffs.
			applyLiveCardHeader(&cp, card)
			d.activateDeliverableViewLocked(&cp, "")
			d.mu.Unlock()
			d.pushDeliverablesDOM()
			return &cp, nil
		}
		d.mu.Unlock()
	}

	snap, err := d.loadDeliverableSnapshotFromProvider(card, artifactVersion)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	snapCopy := cloneTaskDeliverableSnapshot(snap)
	d.cacheByTask[id] = &snapCopy
	if snap.Base.ArtifactVersion > 0 {
		verCopy := cloneTaskDeliverableSnapshot(snap)
		d.cacheByVersion[deliverableVersionKey(id, snap.Base.ArtifactVersion)] = &verCopy
	}
	d.activateDeliverableViewLocked(&snap, "")
	d.mu.Unlock()

	d.pushDeliverablesDOM()
	return &snap, nil
}

func (d *KanbanDeliverablesController) captureKanbanReturnState(openingTaskID string) {
	sbSnap := d.kanban.sidebar.Snapshot()
	var scrollY float64
	var filterDraft string
	for _, tab := range sbSnap.OpenTabs {
		if tab.AppID == d.kanban.appID {
			scrollY = tab.ScrollY
			filterDraft = tab.LocalDraft
			break
		}
	}
	selID := d.kanban.SelectedTaskID()
	if selID == "" {
		selID = openingTaskID
	}

	// Capture live chat state if attached to State.
	var chatRet *ChatReturnState
	if d.kanban.state != nil {
		d.kanban.state.mu.Lock()
		chatRet = &ChatReturnState{
			ChatScrollRow:        d.kanban.state.chatScrollSavedRow,
			ChatFollowEnd:        d.kanban.state.chatFollowEnd,
			ChatDraft:            d.kanban.state.chatInput,
			ComposerFocused:      d.kanban.state.restoreComposerFocus,
			ChatAttachmentsCount: len(d.kanban.state.attachments),
		}
		d.kanban.state.mu.Unlock()
	}

	d.mu.Lock()
	if d.nav.SubView == "cards" {
		d.nav.KanbanReturn = KanbanReturnState{
			SelectedTaskID:       selID,
			KanbanScrollY:        scrollY,
			KanbanFilterDraft:    filterDraft,
			FocusedCardElementID: "card-" + selID,
		}
	}
	if chatRet != nil && d.nav.SubView == "cards" &&
		d.nav.ChatReturn.ChatDraft == "" && d.nav.ChatReturn.ChatScrollRow == 0 && !d.nav.ChatReturn.ComposerFocused {
		d.nav.ChatReturn = *chatRet
	}
	d.nav.NarrowShowingSide = sbSnap.NarrowShowingSide
	d.mu.Unlock()
}

func (d *KanbanDeliverablesController) activateDeliverableViewLocked(snap *TaskDeliverableSnapshot, diffSessionID string) {
	d.nav.SubView = "deliverables"
	d.nav.ActiveTaskID = snap.TaskID
	if diffSessionID != "" {
		d.nav.ActiveDiffSessionID = diffSessionID
		d.nav.ActiveTab = "diff"
		d.nav.FocusedControlID = "diff-view-" + diffSessionID
	} else {
		if d.nav.ActiveTab == "" {
			d.nav.ActiveTab = "summary"
		}
		if len(snap.FailedChecks) > 0 && d.nav.ActiveTab == "summary" {
			d.nav.FocusedControlID = "tab-checks"
		} else if len(snap.Files) > 0 {
			d.nav.FocusedControlID = "file-item-0"
		} else {
			d.nav.FocusedControlID = "btn-back-cards"
		}
	}
	d.nav.FocusableOrder = buildFocusableOrder(snap, d.nav.ActiveDiffSessionID)
	if d.nav.NarrowMode {
		d.nav.NarrowShowingSide = true
	}
	d.recordTraceLocked("open_deliverables", fmt.Sprintf("task=%s v%d cached=%t", snap.TaskID, snap.Base.ArtifactVersion, snap.FromCache))
}

func (d *KanbanDeliverablesController) loadDeliverableSnapshotFromProvider(
	card KanbanCard,
	requestedVersion int,
) (TaskDeliverableSnapshot, error) {
	now := d.now().UTC()
	snap := TaskDeliverableSnapshot{
		TaskID:             card.TaskID,
		Title:              card.Title,
		ReadableSource:     card.ReadableSource,
		Workspace:          card.Workspace,
		AnchorMasterMsgID:  card.AnchorMasterMsgID,
		AcceptanceCriteria: slices.Clone(card.AcceptanceCriteria),
		Status:             card.Status,
		DisplayPhase:       card.DisplayPhase,
		StatusLabelZH:      card.StatusLabelZH,
		TaskVersion:        card.Version,
		ControlVersion:     card.ControlVersion,
		Controller:         card.Controller,
		TakenOver:          card.TakenOver,
		ProgressNote:       card.ProgressNote,
		Evidence:           card.Evidence,
		HandoffRef:         card.HandoffRef,
		Base: DeliverableBaseInfo{
			OriginSegmentID: card.OriginSegmentID,
			SourceSegmentID: card.ActiveSegmentID,
			WorkCopyPath:    card.WorktreePath,
			AttemptID:       card.ActiveAttemptID,
		},
		FromCache:          false,
		ExecutionTriggered: false,
		LoadedAt:           now,
	}

	toolSpec := d.launcher.Probe(d.preferredToolID)

	var bundles []model.WorkCopyArtifactBundle
	var leases []model.WorkCopyLease
	if provider := d.getProvider(); provider != nil {
		d.mu.Lock()
		d.metrics.ArtifactStoreReads++
		d.mu.Unlock()
		var err error
		bundles, err = provider.ListWorkCopyArtifacts(card.TaskID, "")
		if err != nil {
			return TaskDeliverableSnapshot{}, fmt.Errorf("kanban deliverables: list artifacts for %s: %w", card.TaskID, err)
		}
		leases, _ = provider.ListWorkCopyLeases(card.TaskID, "")
	}

	// Sort bundles ascending by ArtifactVersion so available versions are deterministic.
	sort.SliceStable(bundles, func(i, j int) bool {
		if bundles[i].ArtifactVersion != bundles[j].ArtifactVersion {
			return bundles[i].ArtifactVersion < bundles[j].ArtifactVersion
		}
		return bundles[i].CreatedAt.Before(bundles[j].CreatedAt)
	})

	for _, b := range bundles {
		snap.AvailableVersions = append(snap.AvailableVersions, b.ArtifactVersion)
	}

	var chosen *model.WorkCopyArtifactBundle
	if len(bundles) > 0 {
		if requestedVersion > 0 {
			for i := range bundles {
				if bundles[i].ArtifactVersion == requestedVersion {
					chosen = &bundles[i]
					break
				}
			}
		}
		if chosen == nil {
			chosen = &bundles[len(bundles)-1]
		}
	}

	if chosen == nil {
		// Check if at least a lease exists to show base commit/workcopy without fabricating diffs.
		if len(leases) > 0 {
			latestLease := leases[len(leases)-1]
			snap.Base.IsolationMode = latestLease.IsolationMode
			snap.Base.IsGitRepo = latestLease.IsGitRepo
			snap.Base.SourceRootPath = latestLease.SourceRootPath
			snap.Base.WorkCopyPath = latestLease.WorkCopyPath
			snap.Base.BaseCommit = latestLease.BaseCommit
			snap.Base.BaseBranch = latestLease.BaseBranch
			snap.Base.BaseFingerprint = latestLease.BaseFingerprint
			snap.Base.LeaseID = latestLease.LeaseID
			snap.Base.AttemptID = firstNonEmptyKanban(latestLease.AttemptID, snap.Base.AttemptID)
			snap.Base.SourceSegmentID = firstNonEmptyKanban(latestLease.SegmentID, snap.Base.SourceSegmentID)
			snap.Base.BaseLocated = latestLease.BaseCommit != "" || latestLease.BaseFingerprint != ""
			if latestLease.WorkCopyPath != "" {
				snap.ArtifactLocations = append(snap.ArtifactLocations, buildDeliverableLocation(latestLease.WorkCopyPath, "workcopy", toolSpec))
			}
		}
		if !snap.Base.BaseLocated {
			snap.MissingEvidence = append(snap.MissingEvidence, "无法定位基准提交或目录指纹：仅展示当前任务事实与证据缺口，不猜测改动归属。")
		}
		snap.MissingEvidence = append(snap.MissingEvidence, "尚未归档可核查的差异产物包（WorkCopyArtifactBundle）。")
		snap.MissingEvidence = append(snap.MissingEvidence, "尚未记录自动化检查或测试证据。")
		if snap.Summary == "" {
			snap.Summary = firstNonEmptyKanban(card.ProgressNote, card.Evidence, "暂无已归档差异产物")
		}
		return snap, nil
	}

	// Populate verified base & artifact identity strictly from the chosen P3-04 bundle.
	snap.Summary = chosen.Summary
	snap.Base = DeliverableBaseInfo{
		BaseLocated:         chosen.BaseCommit != "" || chosen.BaseFingerprint != "",
		IsolationMode:       chosen.IsolationMode,
		IsGitRepo:           chosen.IsGitRepo,
		SourceRootPath:      chosen.SourceRootPath,
		WorkCopyPath:        chosen.WorkCopyPath,
		BaseCommit:          chosen.BaseCommit,
		BaseBranch:          chosen.BaseBranch,
		CurrentCommit:       chosen.CurrentCommit,
		CurrentSourceHead:   chosen.CurrentSourceHead,
		BranchHeadMoved:     chosen.BranchHeadMoved,
		BaseFingerprint:     chosen.BaseFingerprint,
		ArtifactID:          chosen.ArtifactID,
		ArtifactRef:         chosen.ArtifactRef,
		ArtifactVersion:     chosen.ArtifactVersion,
		AttemptID:           firstNonEmptyKanban(chosen.AttemptID, card.ActiveAttemptID),
		LeaseID:             chosen.LeaseID,
		OriginSegmentID:     card.OriginSegmentID,
		SourceSegmentID:     firstNonEmptyKanban(chosen.SegmentID, card.ActiveSegmentID),
		MasterDraftIntact:   chosen.MasterDraftIntact,
		MasterModifiedFiles: slices.Clone(chosen.MasterModifiedFiles),
		Boundary:            chosen.Boundary,
	}
	if !snap.Base.BaseLocated {
		snap.MissingEvidence = append(snap.MissingEvidence, "产物包缺少基准提交与目录指纹，仅展示当前状态，不猜测改动归属。")
	}

	// Load full patch text from bundle or archived changes.patch fallback.
	unifiedDiff := chosen.UnifiedDiff
	if unifiedDiff == "" && strings.TrimSpace(chosen.PatchPath) != "" {
		if raw, err := readBoundedFile(chosen.PatchPath, 2*1024*1024); err == nil {
			unifiedDiff = string(raw)
		}
	}
	perFileDiffs := splitUnifiedDiffByFile(unifiedDiff, chosen.WorkCopyPath, chosen.SourceRootPath)

	// Build file entries with large / binary / missing detection and original-tool entry.
	for _, fc := range chosen.ChangedFiles {
		normRel := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(fc.Path), "./"))
		fileDiff := lookupPerFileDiff(perFileDiffs, normRel)
		entry := d.inspectDeliverableFile(chosen.WorkCopyPath, fc, normRel, fileDiff, toolSpec)
		snap.Files = append(snap.Files, entry)
	}

	// Build structured verification / failed check evidence.
	allowedRoots := nonEmptyPaths(chosen.ArchiveDir, chosen.WorkCopyPath, chosen.SourceRootPath)
	for _, ev := range chosen.TestEvidence {
		ce := DeliverableCheckEntry{
			Command:    ev.Command,
			Passed:     ev.Passed,
			ExitCode:   ev.ExitCode,
			Summary:    ev.Summary,
			OutputRef:  ev.OutputRef,
			RecordedAt: ev.RecordedAt,
		}
		if ref := strings.TrimSpace(ev.OutputRef); ref != "" {
			if resolved, ok := resolvePathWithinRoots(ref, allowedRoots); ok {
				if info, sErr := os.Stat(resolved); sErr != nil || info.IsDir() {
					ce.OutputMissing = true
				} else if raw, rErr := readBoundedFile(resolved, DefaultCheckOutputMaxBytes); rErr == nil {
					ce.OutputExcerpt = string(raw)
					ce.OutputTruncated = info.Size() > DefaultCheckOutputMaxBytes
				}
			}
		}
		snap.Checks = append(snap.Checks, ce)
		if !ce.Passed {
			snap.FailedChecks = append(snap.FailedChecks, ce)
		}
	}
	if len(snap.Checks) == 0 {
		snap.MissingEvidence = append(snap.MissingEvidence, "尚未记录测试或检查结果。")
	}
	if len(snap.FailedChecks) > 0 {
		snap.MissingEvidence = append(snap.MissingEvidence, fmt.Sprintf("存在 %d 项失败检查尚未通过。", len(snap.FailedChecks)))
	}

	// Collect deliverable & artifact locations (deduplicated).
	seenLocs := make(map[string]bool)
	addLoc := func(p, kind string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := pathCompareKeyP401(p)
		if seenLocs[key] {
			return
		}
		seenLocs[key] = true
		snap.ArtifactLocations = append(snap.ArtifactLocations, buildDeliverableLocation(p, kind, toolSpec))
	}
	addLoc(chosen.ManifestPath, "manifest")
	addLoc(chosen.PatchPath, "patch")
	addLoc(chosen.TestEvidencePath, "test_evidence")
	addLoc(chosen.WorkCopyPath, "workcopy")
	for _, loc := range chosen.ArtifactLocations {
		addLoc(loc, "artifact")
	}
	for _, reused := range card.ReusedArtifacts {
		addLoc(reused, "artifact")
	}

	return snap, nil
}

func (d *KanbanDeliverablesController) inspectDeliverableFile(
	workCopyPath string,
	fc model.WorkCopyFileChange,
	normRel string,
	fileDiff string,
	toolSpec ExternalToolSpec,
) DeliverableFileEntry {
	entry := DeliverableFileEntry{
		Path:               normRel,
		Status:             fc.Status,
		SizeBytes:          fc.SizeBytes,
		SHA256:             fc.SHA256,
		IsBinary:           fc.IsBinary,
		Truncated:          fc.Truncated,
		FileDiff:           fileDiff,
		DiffTotalLines:     countDiffLines(fileDiff),
		OpenInOriginalTool: toolSpec,
	}

	if strings.TrimSpace(workCopyPath) != "" {
		if abs, ok := resolvePathWithinRoots(filepath.Join(workCopyPath, filepath.FromSlash(normRel)), []string{workCopyPath}); ok {
			entry.LivePath = abs
			info, err := os.Stat(abs)
			if err != nil {
				if fc.Status != "deleted" {
					entry.IsMissing = true
					entry.DegradedReason = "file_missing"
					entry.DegradedHint = "原路径文件已缺失或被移动；已保留归档差异快照与路径记录。"
				}
			} else if !info.IsDir() {
				entry.SizeBytes = info.Size()
				if entry.SizeBytes > d.largeFileThresh {
					entry.IsLarge = true
					entry.Truncated = true
				}
				// Sniff binary only from first 8 KiB (O(1) memory even for huge files).
				if sniff, sErr := readBoundedFile(abs, p401BinarySniffBytes); sErr == nil {
					if isBinaryBytesP401(sniff) {
						entry.IsBinary = true
						entry.MimeHint = http.DetectContentType(sniff)
					} else {
						entry.MimeHint = "text/plain; charset=utf-8"
					}
				}
				if entry.SHA256 == "" {
					if h, hErr := sha256FileP401(abs); hErr == nil {
						entry.SHA256 = h
					}
				}
			}
		}
	}

	if entry.IsBinary {
		entry.FileDiff = ""
		entry.DiffTotalLines = 0
		entry.DegradedReason = "binary_file"
		entry.DegradedHint = fmt.Sprintf("二进制文件（%s，%d 字节）不支持逐行文本差异；已展示校验摘要，可使用原工具打开。", firstNonEmptyKanban(entry.MimeHint, "application/octet-stream"), entry.SizeBytes)
	} else if entry.IsLarge && entry.DegradedReason == "" {
		entry.DegradedReason = "large_file"
		entry.DegradedHint = fmt.Sprintf("大文件（%d 字节，超过 %d 字节阈值）：已切换为按需分页读取片段，未全量载入内存。", entry.SizeBytes, d.largeFileThresh)
	}
	return entry
}

func deliverableVersionKey(taskID string, ver int) string {
	return fmt.Sprintf("%s#v%d", strings.TrimSpace(taskID), ver)
}

func applyLiveCardHeader(snap *TaskDeliverableSnapshot, card KanbanCard) {
	snap.Title = card.Title
	snap.Status = card.Status
	snap.DisplayPhase = card.DisplayPhase
	snap.StatusLabelZH = card.StatusLabelZH
	snap.TaskVersion = card.Version
	snap.ControlVersion = card.ControlVersion
	snap.Controller = card.Controller
	snap.TakenOver = card.TakenOver
	snap.ProgressNote = card.ProgressNote
	snap.Evidence = card.Evidence
	snap.HandoffRef = card.HandoffRef
}

func cloneTaskDeliverableSnapshot(s TaskDeliverableSnapshot) TaskDeliverableSnapshot {
	cp := s
	cp.AcceptanceCriteria = slices.Clone(s.AcceptanceCriteria)
	cp.Base.MasterModifiedFiles = slices.Clone(s.Base.MasterModifiedFiles)
	cp.Files = slices.Clone(s.Files)
	cp.Checks = slices.Clone(s.Checks)
	cp.FailedChecks = slices.Clone(s.FailedChecks)
	cp.ArtifactLocations = slices.Clone(s.ArtifactLocations)
	cp.MissingEvidence = slices.Clone(s.MissingEvidence)
	cp.AvailableVersions = slices.Clone(s.AvailableVersions)
	return cp
}

func buildDeliverableLocation(p, kind string, tool ExternalToolSpec) DeliverableLocation {
	clean := filepath.Clean(p)
	loc := DeliverableLocation{
		Path:               clean,
		Kind:               kind,
		OpenInOriginalTool: tool,
	}
	if info, err := os.Stat(clean); err == nil {
		loc.Exists = true
		if !info.IsDir() {
			loc.SizeBytes = info.Size()
		}
	}
	return loc
}
