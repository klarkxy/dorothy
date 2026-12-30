package ui

import (
	"bytes"
	"fmt"
	"html"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

// RenderKanbanDeliverablesHTML renders the self-contained offline HTML view for
// P4-01 task deliverables, diffs, verification checks, and artifact locations
// inside Dorothy's reused Kanban side WebView (Issue #32, D149, V4-01).
func RenderKanbanDeliverablesHTML(
	snap TaskDeliverableSnapshot,
	activeDiff *OpenDiffSession,
	activeConflict *DiffWriteConflict,
	nav DeliverablesNavigationState,
	dark bool,
) string {
	return RenderKanbanDeliverablesDocument(snap, activeDiff, activeConflict, nav, "", 0, "", dark)
}

// RenderKanbanDeliverablesDocument renders the self-contained offline HTML view
// with non-secret host binding metadata (data-view-id, data-nav-epoch, data-origin)
// and #doro-app-root in-place DOM patching so native dorothyKanban.Dispatch works
// seamlessly without ever exposing ChannelToken or secrets.
func RenderKanbanDeliverablesDocument(
	snap TaskDeliverableSnapshot,
	activeDiff *OpenDiffSession,
	activeConflict *DiffWriteConflict,
	nav DeliverablesNavigationState,
	viewID string,
	navEpoch uint64,
	origin string,
	dark bool,
) string {
	themeAttr := "light"
	if dark {
		themeAttr = "dark"
	}
	themeVars := buildWebViewThemeVars(dark, 0, "")

	var body strings.Builder

	// Top return navigation bar preserving both chat and Kanban card return positions.
	narrowAttr := "false"
	if nav.NarrowMode {
		narrowAttr = "true"
	}
	fmt.Fprintf(&body, `<nav class="dlv-nav" role="navigation" aria-label="交付物返回导航" data-narrow="%s" data-viewport="%dx%d" data-focused="%s">`,
		narrowAttr, nav.ViewportWidth, nav.ViewportHeight, html.EscapeString(nav.FocusedControlID))
	fmt.Fprintf(&body, `<button id="btn-back-chat" type="button" class="act" tabindex="0" data-dlv-action="back_to_chat">← 返回对话</button>`)
	fmt.Fprintf(&body, `<button id="btn-back-cards" type="button" class="act" tabindex="0" data-dlv-action="back_to_cards">← 返回任务卡</button>`)
	fmt.Fprintf(&body, `<span class="nav-hint">快捷键：Esc 返回 · j/k 切文件 · [/] 翻页</span></nav>`)

	// Header: Task Goal, Status, Actual Base Commit/Fingerprint, Source Segment & Version.
	fmt.Fprintf(&body, `<header class="card dlv-head" data-task-id="%s" data-task-version="%d" data-artifact-version="%d" data-source-segment-id="%s">`,
		html.EscapeString(snap.TaskID),
		snap.TaskVersion,
		snap.Base.ArtifactVersion,
		html.EscapeString(snap.Base.SourceSegmentID),
	)
	fmt.Fprintf(&body, `<div class="row"><h1>%s</h1><span class="badge">%s</span></div>`,
		html.EscapeString(snap.Title),
		html.EscapeString(firstNonEmptyKanban(snap.StatusLabelZH, snap.Status)),
	)

	var meta []string
	meta = append(meta, "任务: "+snap.TaskID)
	if snap.Base.SourceSegmentID != "" {
		meta = append(meta, "源段: "+snap.Base.SourceSegmentID)
	}
	if snap.Base.ArtifactVersion > 0 {
		meta = append(meta, fmt.Sprintf("产物版本: v%d", snap.Base.ArtifactVersion))
	}
	if snap.Base.BaseCommit != "" {
		shortBase := snap.Base.BaseCommit
		if len(shortBase) > 12 {
			shortBase = shortBase[:12]
		}
		baseLabel := "实际基准: " + shortBase
		if snap.Base.BaseBranch != "" {
			baseLabel += " (" + snap.Base.BaseBranch + ")"
		}
		meta = append(meta, baseLabel)
	} else if snap.Base.BaseFingerprint != "" {
		shortFP := snap.Base.BaseFingerprint
		if len(shortFP) > 12 {
			shortFP = shortFP[:12]
		}
		meta = append(meta, "目录指纹基准: "+shortFP)
	} else {
		meta = append(meta, "基准: 未定位")
	}
	if snap.FromCache {
		meta = append(meta, "缓存命中（未重跑任务）")
	}
	fmt.Fprintf(&body, `<div class="meta">%s</div>`, html.EscapeString(strings.Join(meta, " · ")))

	if snap.Summary != "" {
		fmt.Fprintf(&body, `<p class="summary">%s</p>`, html.EscapeString(snap.Summary))
	}
	if len(snap.AcceptanceCriteria) > 0 {
		body.WriteString(`<div class="criteria"><strong>目标与验收条件：</strong><ul>`)
		for _, c := range snap.AcceptanceCriteria {
			fmt.Fprintf(&body, `<li>%s</li>`, html.EscapeString(c))
		}
		body.WriteString(`</ul></div>`)
	}
	if snap.Base.BranchHeadMoved {
		body.WriteString(`<div class="banner warn" role="status">提示：源仓库主分支 HEAD 已向前移动，当前差异仍锚定在原基准提交，未覆盖主人工作区。</div>`)
	}
	if len(snap.MissingEvidence) > 0 {
		body.WriteString(`<div class="banner warn" role="status" data-missing-evidence="true"><strong>证据缺口：</strong><ul>`)
		for _, gap := range snap.MissingEvidence {
			fmt.Fprintf(&body, `<li>%s</li>`, html.EscapeString(gap))
		}
		body.WriteString(`</ul></div>`)
	}
	body.WriteString(`</header>`)

	// Sub-tabs with explicit ARIA tablist -> tabpanel association.
	activeTab := strings.TrimSpace(nav.ActiveTab)
	if activeTab == "" {
		activeTab = "summary"
	}
	tabs := []struct {
		id       string
		controls string
		label    string
	}{
		{"summary", "panel-files panel-checks panel-artifacts", "概览"},
		{"diff", "panel-files", fmt.Sprintf("文件差异 (%d)", len(snap.Files))},
		{"checks", "panel-checks", fmt.Sprintf("验证结果 (%d/%d 失败)", len(snap.FailedChecks), len(snap.Checks))},
		{"artifacts", "panel-artifacts", fmt.Sprintf("交付物位置 (%d)", len(snap.ArtifactLocations))},
	}
	body.WriteString(`<div class="tabs" role="tablist" aria-label="交付物分区">`)
	for _, t := range tabs {
		sel := "false"
		cls := "tab"
		if activeTab == t.id {
			sel = "true"
			cls = "tab active"
		}
		fmt.Fprintf(&body, `<button id="tab-%s" type="button" role="tab" aria-selected="%s" aria-controls="%s" class="%s" tabindex="0" data-dlv-action="switch_tab" data-tab="%s">%s</button>`,
			t.id, sel, t.controls, cls, t.id, html.EscapeString(t.label))
	}
	body.WriteString(`</div>`)

	filesHiddenAttr := ""
	if activeTab != "summary" && activeTab != "diff" {
		filesHiddenAttr = " hidden"
	}
	checksHiddenAttr := ""
	if activeTab != "summary" && activeTab != "checks" {
		checksHiddenAttr = " hidden"
	}
	artifactsHiddenAttr := ""
	if activeTab != "summary" && activeTab != "artifacts" {
		artifactsHiddenAttr = " hidden"
	}

	// Conflict banner if stale write-back or concurrent disk mutation occurred.
	if activeConflict != nil {
		conflictAlertSummary := fmt.Sprintf("写入冲突：已保留当前现稿（%s）。文件 %s 在打开 v%d 差异后发生变化（最新产物 v%d）。",
			activeConflict.Reason, activeConflict.FilePath, activeConflict.OpenedArtifactVersion, activeConflict.LatestArtifactVersion)
		fmt.Fprintf(&body, `<section class="card conflict" role="alert" data-live-alert="%s" data-conflict-id="%s" data-draft-preserved="true">`,
			html.EscapeString(conflictAlertSummary), html.EscapeString(activeConflict.ConflictID))
		fmt.Fprintf(&body, `<h2>写入冲突：已保留当前现稿（%s）</h2>`, html.EscapeString(activeConflict.Reason))
		fmt.Fprintf(&body, `<p class="muted">文件 %s 在打开 v%d 差异后发生变化（最新产物 v%d）。以下为新旧版本差异：</p>`,
			html.EscapeString(activeConflict.FilePath), activeConflict.OpenedArtifactVersion, activeConflict.LatestArtifactVersion)
		if activeConflict.OldVsNewDiff != "" {
			fmt.Fprintf(&body, `<pre class="diff-code" data-old-vs-new="true">%s</pre>`, html.EscapeString(activeConflict.OldVsNewDiff))
		}
		if activeConflict.CurrentVsProposedDiff != "" {
			fmt.Fprintf(&body, `<details><summary>现稿 vs 过期建议差异</summary><pre class="diff-code">%s</pre></details>`, html.EscapeString(activeConflict.CurrentVsProposedDiff))
		}
		fmt.Fprintf(&body, `<div class="actions"><button type="button" class="act" data-dlv-action="relocate_latest" data-diff-session-id="%s">重新定位到最新版本</button></div>`,
			html.EscapeString(activeConflict.DiffSessionID))
		body.WriteString(`</section>`)
	}

	// Changed files list & active file diff viewer.
	fmt.Fprintf(&body, `<section id="panel-files" role="tabpanel" aria-labelledby="tab-diff" class="card" data-section="files"%s><h2>变更文件与差异</h2>`, filesHiddenAttr)
	if len(snap.Files) == 0 {
		body.WriteString(`<p class="muted">当前产物包未记录文件改动。</p>`)
	} else {
		body.WriteString(`<ul class="file-list">`)
		for i, f := range snap.Files {
			activeCls := ""
			if activeDiff != nil && activeDiff.FilePath == f.Path {
				activeCls = " active"
			}
			flags := []string{f.Status}
			if f.IsBinary {
				flags = append(flags, "二进制")
			}
			if f.IsLarge {
				flags = append(flags, "大文件按需分页")
			}
			if f.IsMissing {
				flags = append(flags, "文件缺失")
			}
			fmt.Fprintf(&body, `<li class="file-item%s"><button id="file-item-%d" type="button" class="file-btn" tabindex="0" data-dlv-action="open_diff" data-task-id="%s" data-artifact-version="%d" data-file-path="%s"><span>%s</span><span class="pill">%s</span></button></li>`,
				activeCls, i, html.EscapeString(snap.TaskID), snap.Base.ArtifactVersion, html.EscapeString(f.Path),
				html.EscapeString(f.Path), html.EscapeString(strings.Join(flags, " · ")))
		}
		body.WriteString(`</ul>`)
	}

	if activeDiff != nil {
		fmt.Fprintf(&body, `<div id="diff-view-%s" class="diff-pane" data-diff-session-id="%s" data-task-id="%s" data-source-segment-id="%s" data-artifact-version="%d" data-base-commit="%s" data-file-path="%s">`,
			html.EscapeString(activeDiff.DiffSessionID),
			html.EscapeString(activeDiff.DiffSessionID),
			html.EscapeString(activeDiff.TaskID),
			html.EscapeString(activeDiff.SourceSegmentID),
			activeDiff.ArtifactVersion,
			html.EscapeString(activeDiff.BaseCommit),
			html.EscapeString(activeDiff.FilePath),
		)
		fmt.Fprintf(&body, `<div class="row"><strong>%s</strong><span class="meta">绑定：%s · v%d · 段 %s</span></div>`,
			html.EscapeString(activeDiff.FilePath),
			html.EscapeString(activeDiff.TaskID),
			activeDiff.ArtifactVersion,
			html.EscapeString(firstNonEmptyKanban(activeDiff.SourceSegmentID, "-")),
		)

		// Original tool open button (always preserved, with honest unavailable state).
		toolLabel := fmt.Sprintf("在原工具打开（%s）", activeDiff.OpenInOriginalTool.DisplayName)
		if !activeDiff.OpenInOriginalTool.Available {
			toolLabel += " · 不可用"
		}
		fmt.Fprintf(&body, `<div class="actions">`)
		fmt.Fprintf(&body, `<button id="btn-open-external" type="button" class="act" tabindex="0" data-dlv-action="open_external_tool" data-diff-session-id="%s" data-tool-available="%t">%s</button>`,
			html.EscapeString(activeDiff.DiffSessionID), activeDiff.OpenInOriginalTool.Available, html.EscapeString(toolLabel))
		if activeDiff.IsLarge && !activeDiff.IsBinary && !activeDiff.IsMissing {
			fmt.Fprintf(&body, `<button type="button" class="act" tabindex="0" data-dlv-action="read_file_slice" data-diff-session-id="%s" data-offset="%d">按需读取下一片段</button>`,
				html.EscapeString(activeDiff.DiffSessionID), nav.FileSliceOffsetBytes+DefaultFileSliceBytes)
		}
		fmt.Fprintf(&body, `<button id="btn-takeover-segment" type="button" class="act" tabindex="0" data-dlv-action="takeover_diff_segment" data-diff-session-id="%s" data-control-version="%d">切入并接管分叉段</button>`,
			html.EscapeString(activeDiff.DiffSessionID), snap.ControlVersion)
		body.WriteString(`</div>`)

		if activeDiff.DegradedHint != "" {
			fmt.Fprintf(&body, `<div class="banner warn" role="status" data-degraded-reason="%s">%s</div>`,
				html.EscapeString(activeDiff.DegradedReason), html.EscapeString(activeDiff.DegradedHint))
		}
		if !activeDiff.OpenInOriginalTool.Available && activeDiff.OpenInOriginalTool.Reason != "" {
			fmt.Fprintf(&body, `<div class="meta">原工具状态：%s（保留可复制路径）</div>`, html.EscapeString(activeDiff.OpenInOriginalTool.Reason))
		}

		if activeDiff.IsBinary {
			fmt.Fprintf(&body, `<div class="meta">二进制摘要：MIME=%s · 大小=%d 字节 · SHA256=%s</div>`,
				html.EscapeString(firstNonEmptyKanban(activeDiff.MimeHint, "application/octet-stream")),
				activeDiff.OpenedSizeBytes,
				html.EscapeString(activeDiff.OpenedSHA256))
		} else if activeDiff.ArchivedFileDiff != "" {
			preview := truncateDiffLines(activeDiff.ArchivedFileDiff, DefaultDiffSliceLines)
			fmt.Fprintf(&body, `<pre class="diff-code">%s</pre>`, html.EscapeString(preview))
		} else {
			body.WriteString(`<p class="muted">该文件暂无归档文本差异片段。</p>`)
		}

		// Follow-up requirement input anchored strictly to this diff session.
		fmt.Fprintf(&body, `<div class="followup-box"><input id="input-followup" type="text" class="kb-input" tabindex="0" data-followup-input="%s" placeholder="针对此差异（%s@v%d）补充要求…"><button id="btn-submit-followup" type="button" class="act" tabindex="0" data-dlv-action="append_followup" data-diff-session-id="%s">绑定差异补充要求</button></div>`,
			html.EscapeString(activeDiff.DiffSessionID),
			html.EscapeString(activeDiff.FilePath),
			activeDiff.ArtifactVersion,
			html.EscapeString(activeDiff.DiffSessionID),
		)
		body.WriteString(`</div>`)
	}
	body.WriteString(`</section>`)

	// Verification & Failed Checks section.
	fmt.Fprintf(&body, `<section id="panel-checks" role="tabpanel" aria-labelledby="tab-checks" class="card" data-section="checks"%s><h2>验证与失败检查</h2>`, checksHiddenAttr)
	if len(snap.Checks) == 0 {
		body.WriteString(`<p class="muted">暂无测试或检查输出记录。</p>`)
	} else {
		for _, chk := range snap.Checks {
			cls := "check-row ok"
			statusText := "通过"
			if !chk.Passed {
				cls = "check-row fail"
				statusText = fmt.Sprintf("失败 (exit %d)", chk.ExitCode)
			}
			fmt.Fprintf(&body, `<div class="%s"><div class="row"><code>%s</code><span class="pill">%s</span></div>`,
				cls, html.EscapeString(firstNonEmptyKanban(chk.Command, "check")), html.EscapeString(statusText))
			if chk.Summary != "" {
				fmt.Fprintf(&body, `<div class="meta">%s</div>`, html.EscapeString(chk.Summary))
			}
			if chk.OutputMissing {
				body.WriteString(`<div class="meta">日志输出文件已缺失。</div>`)
			} else if chk.OutputExcerpt != "" {
				fmt.Fprintf(&body, `<pre class="diff-code">%s</pre>`, html.EscapeString(chk.OutputExcerpt))
			}
			body.WriteString(`</div>`)
		}
	}
	body.WriteString(`</section>`)

	// Artifact Locations section.
	fmt.Fprintf(&body, `<section id="panel-artifacts" role="tabpanel" aria-labelledby="tab-artifacts" class="card" data-section="artifacts"%s><h2>交付物与证据位置</h2>`, artifactsHiddenAttr)
	if len(snap.ArtifactLocations) == 0 {
		body.WriteString(`<p class="muted">暂无归档位置记录。</p>`)
	} else {
		body.WriteString(`<ul class="loc-list">`)
		for _, loc := range snap.ArtifactLocations {
			existLabel := "存在"
			if !loc.Exists {
				existLabel = "缺失"
			}
			fmt.Fprintf(&body, `<li><span class="pill">%s</span> <code>%s</code> <span class="meta">(%s)</span></li>`,
				html.EscapeString(loc.Kind), html.EscapeString(loc.Path), existLabel)
		}
		body.WriteString(`</ul>`)
	}
	if snap.Base.Boundary.Note != "" {
		fmt.Fprintf(&body, `<p class="meta">隔离边界：%s</p>`, html.EscapeString(snap.Base.Boundary.Note))
	}
	body.WriteString(`</section>`)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'">
<title>Dorothy 任务交付物与差异</title>
<style>
%s
  body { margin: 0; padding: 12px; background: var(--doro-canvas); color: var(--doro-text); font: 13px/1.55 system-ui, -apple-system, sans-serif; }
  h1 { font-size: 15.5px; margin: 0; }
  h2 { font-size: 13px; margin: 0 0 8px 0; }
  .dlv-nav { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-bottom: 10px; }
  .nav-hint { font-size: 11px; color: var(--doro-text-muted); margin-left: auto; }
  .card { background: var(--doro-surface); border: 1px solid var(--doro-line); border-radius: 10px; padding: 10px 12px; margin-bottom: 10px; }
  .card.conflict { border-color: var(--doro-danger); }
  .row { display: flex; justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap; }
  .badge { display: inline-block; padding: 1px 8px; border-radius: 99px; font-size: 11px; font-weight: 600; background: var(--doro-primary); color: var(--doro-on-primary); }
  .pill { display: inline-block; padding: 1px 6px; border-radius: 6px; font-size: 11px; border: 1px solid var(--doro-line); }
  .meta, .muted { font-size: 11.5px; color: var(--doro-text-muted); margin-top: 4px; }
  .summary { margin: 6px 0; }
  .banner { margin-top: 8px; padding: 7px 9px; border-radius: 7px; font-size: 12px; }
  .banner.warn { background: var(--doro-warning-soft); color: var(--doro-warning); }
  .tabs { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 10px; }
  .tab { font: inherit; font-size: 12px; padding: 4px 10px; border-radius: 7px; border: 1px solid var(--doro-control-border); background: transparent; color: inherit; cursor: pointer; }
  .tab.active { border-color: var(--doro-primary); color: var(--doro-primary); font-weight: 600; }
  .file-list, .loc-list { list-style: none; padding: 0; margin: 0; }
  .file-item { margin-bottom: 5px; }
  .file-btn { width: 100%%; display: flex; justify-content: space-between; align-items: center; text-align: left; font: inherit; padding: 6px 8px; border-radius: 7px; border: 1px solid var(--doro-control-border); background: transparent; color: inherit; cursor: pointer; }
  .file-item.active .file-btn { border-color: var(--doro-primary); }
  .diff-pane { margin-top: 10px; padding-top: 10px; border-top: 1px solid var(--doro-line); }
  .diff-code { background: var(--doro-surface-alt); padding: 8px 10px; border-radius: 7px; overflow-x: auto; font: 12px/1.45 ui-monospace, SFMono-Regular, Consolas, monospace; white-space: pre; }
  .check-row { padding: 7px 9px; border-radius: 7px; margin-bottom: 6px; border: 1px solid var(--doro-line); }
  .check-row.ok { background: var(--doro-success-soft); color: var(--doro-success); }
  .check-row.fail { background: var(--doro-danger-soft); color: var(--doro-danger); }
  .actions { display: flex; flex-wrap: wrap; gap: 6px; margin: 8px 0; }
  .followup-box { display: flex; gap: 6px; margin-top: 8px; }
  .kb-input { flex: 1; min-width: 0; padding: 5px 8px; font: inherit; font-size: 12px; border-radius: 6px; border: 1px solid var(--doro-control-border); background: transparent; color: inherit; }
  button.act { font: inherit; font-size: 11.5px; padding: 4px 9px; border-radius: 6px; border: 1px solid var(--doro-control-border); background: transparent; color: inherit; cursor: pointer; }
  button:focus-visible, input:focus-visible, select:focus-visible, textarea:focus-visible, a:focus-visible, [tabindex]:focus-visible { outline: 2px solid var(--doro-focus); outline-offset: 2px; }
  .sr-only { position: absolute; width: 1px; height: 1px; padding: 0; margin: -1px; overflow: hidden; clip: rect(0, 0, 0, 0); white-space: nowrap; border: 0; }
  [hidden] { display: none !important; }
  @media (max-width: 560px) {
    body { padding: 8px; font-size: 12.5px; }
    .nav-hint { display: none; }
    .followup-box { flex-direction: column; }
  }
</style>
</head>
<body data-offline="true" data-theme="%s" data-view-id="%s" data-nav-epoch="%d" data-origin="%s">
<div id="doro-dlv-feedback" class="sr-only" role="status" aria-live="polite" aria-atomic="true"></div>
<div id="doro-app-root">%s</div>
<script>
(function(){
  function extractLiveText(node, attrName) {
    if (!node) return '';
    var explicit = attrName && node.getAttribute ? (node.getAttribute(attrName) || '') : '';
    if (explicit) return explicit.replace(/\s+/g, ' ').trim();
    if (node.cloneNode) {
      var clone = node.cloneNode(true);
      if (clone && clone.querySelectorAll) {
        var ignored = clone.querySelectorAll('pre, details, button, script, style');
        for (var k = 0; k < ignored.length; k++) {
          if (ignored[k].parentNode) ignored[k].parentNode.removeChild(ignored[k]);
        }
      }
      return ((clone && clone.textContent) || '').replace(/\s+/g, ' ').trim();
    }
    return (node.textContent || '').replace(/\s+/g, ' ').trim();
  }
  function collectLiveNotice(container) {
    var alerts = [];
    var statuses = [];
    if (container && container.querySelectorAll) {
      var alertNodes = container.querySelectorAll('[role="alert"]');
      for (var i = 0; i < alertNodes.length; i++) {
        var at = extractLiveText(alertNodes[i], 'data-live-alert');
        if (at) alerts.push(at);
      }
      var statusNodes = container.querySelectorAll('[role="status"]');
      for (var j = 0; j < statusNodes.length; j++) {
        var st = extractLiveText(statusNodes[j], 'data-live-status');
        if (st) statuses.push(st);
      }
    }
    return {
      alertText: alerts.join(' '),
      statusText: statuses.join(' ')
    };
  }
  window.__dorothySystemApplyUpdate = function(nextBodyHTML, nextBoot) {
    var root = document.getElementById('doro-app-root');
    if (!root || typeof nextBodyHTML !== 'string') return false;
    var prevNotice = collectLiveNotice(root);
    var scrollY = window.scrollY || 0;
    var drafts = {};
    var inputs = root.querySelectorAll('input[data-followup-input]');
    for (var i = 0; i < inputs.length; i++) {
      var sid = inputs[i].getAttribute('data-followup-input') || '';
      if (sid && inputs[i].value) drafts[sid] = inputs[i].value;
    }
    var activeEl = document.activeElement;
    var focusId = activeEl && activeEl.id ? activeEl.id : '';
    var selStart = activeEl && typeof activeEl.selectionStart === 'number' ? activeEl.selectionStart : null;
    var selEnd = activeEl && typeof activeEl.selectionEnd === 'number' ? activeEl.selectionEnd : null;
    root.innerHTML = nextBodyHTML;
    var nextNotice = collectLiveNotice(root);
    var feedback = document.getElementById('doro-dlv-feedback');
    if (feedback) {
      var targetRole = 'status';
      var targetLive = 'polite';
      var targetText = '';
      if (nextNotice.alertText) {
        targetRole = 'alert';
        targetLive = 'assertive';
        targetText = nextNotice.alertText;
      } else if (nextNotice.statusText) {
        targetRole = 'status';
        targetLive = 'polite';
        targetText = nextNotice.statusText;
      }
      var noticeChanged = nextNotice.alertText !== prevNotice.alertText || nextNotice.statusText !== prevNotice.statusText;
      var curRole = feedback.getAttribute ? (feedback.getAttribute('role') || '') : '';
      var curLive = feedback.getAttribute ? (feedback.getAttribute('aria-live') || '') : '';
      var curText = feedback.textContent || '';
      if (noticeChanged || (curRole === 'alert' && !nextNotice.alertText)) {
        if (curRole !== targetRole) feedback.setAttribute('role', targetRole);
        if (curLive !== targetLive) feedback.setAttribute('aria-live', targetLive);
        if (curText !== targetText) feedback.textContent = targetText;
      }
    }
    if (nextBoot && typeof nextBoot === 'object') {
      if (nextBoot.view_id) document.body.setAttribute('data-view-id', String(nextBoot.view_id));
      if (typeof nextBoot.nav_epoch === 'number') document.body.setAttribute('data-nav-epoch', String(nextBoot.nav_epoch));
      if (nextBoot.origin) document.body.setAttribute('data-origin', String(nextBoot.origin));
    }
    var nextInputs = root.querySelectorAll('input[data-followup-input]');
    for (var j = 0; j < nextInputs.length; j++) {
      var nsid = nextInputs[j].getAttribute('data-followup-input') || '';
      if (nsid && drafts[nsid] !== undefined) nextInputs[j].value = drafts[nsid];
    }
    if (focusId) {
      var restored = document.getElementById(focusId);
      if (restored && typeof restored.focus === 'function') {
        restored.focus();
        if (selStart !== null && selEnd !== null && typeof restored.setSelectionRange === 'function') {
          try { restored.setSelectionRange(selStart, selEnd); } catch (_) {}
        }
      }
    }
    if (typeof window.scrollTo === 'function') window.scrollTo(0, scrollY);
    return true;
  };
  window.__dorothyDeliverablesDispatch = function(payload) {
    var enriched = Object.assign({
      view_id: document.body.getAttribute('data-view-id') || '',
      nav_epoch: Number(document.body.getAttribute('data-nav-epoch') || '0') || 0,
      origin: document.body.getAttribute('data-origin') || ''
    }, payload || {});
    if (window.dorothyKanbanHost && typeof window.dorothyKanbanHost.postCommand === 'function') {
      return window.dorothyKanbanHost.postCommand(enriched);
    }
    if (window.mygo && typeof window.mygo.call === 'function') {
      return window.mygo.call('dorothyKanban.Dispatch', JSON.stringify(enriched));
    }
  };
  document.addEventListener('click', function(ev) {
    var btn = ev.target && ev.target.closest ? ev.target.closest('[data-dlv-action]') : null;
    if (!btn) return;
    var action = btn.getAttribute('data-dlv-action') || '';
    var payload = {
      action: action,
      task_id: btn.getAttribute('data-task-id') || undefined,
      artifact_version: Number(btn.getAttribute('data-artifact-version') || '0') || undefined,
      file_path: btn.getAttribute('data-file-path') || undefined,
      diff_session_id: btn.getAttribute('data-diff-session-id') || undefined,
      tab: btn.getAttribute('data-tab') || undefined,
      offset_bytes: Number(btn.getAttribute('data-offset') || '0') || undefined,
      expected_control_version: Number(btn.getAttribute('data-control-version') || '0') || undefined
    };
    if (action === 'append_followup') {
      var inputs = document.querySelectorAll('input[data-followup-input]');
      var input = null;
      for (var i = 0; i < inputs.length; i++) {
        if (inputs[i].getAttribute('data-followup-input') === (payload.diff_session_id || '')) {
          input = inputs[i];
          break;
        }
      }
      var txt = input ? (input.value || '').trim() : '';
      if (!txt) { if (input) input.focus(); return; }
      payload.text = txt;
    }
    window.__dorothyDeliverablesDispatch(payload);
  });
  document.addEventListener('keydown', function(ev) {
    if (ev.target && (ev.target.tagName === 'INPUT' || ev.target.tagName === 'TEXTAREA')) {
      if (ev.key === 'Escape') { ev.target.blur(); }
      return;
    }
    if (ev.key === 'Escape') {
      window.__dorothyDeliverablesDispatch({ action: 'back_to_cards' });
    }
  });
})();
</script>
</body>
</html>`,
		themeVars,
		themeAttr,
		html.EscapeString(viewID),
		navEpoch,
		html.EscapeString(origin),
		body.String(),
	)
}

var (
	sanitizeWinUserPathRe    = regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\\s"'<>]+`)
	sanitizeUnixUserPathRe   = regexp.MustCompile(`/(?:Users|home)/[^/\s"'<>]+`)
	sanitizeAuthHeaderRe     = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._\-~+/=]{2,}`)
	sanitizeJSONEscSecretRe  = regexp.MustCompile(`(?i)(\\"(?:api[_-]?key|token|secret|password|authorization)\\"\s*:\s*\\")(?:[^\\]|\\\\|\\[^"])*(\\")`)
	sanitizeJSONSecretRe     = regexp.MustCompile(`(?i)("(?:api[_-]?key|token|secret|password|authorization)"\s*:\s*")(?:[^"\\]|\\.)*(")`)
	sanitizeSecretKVQuotedRe = regexp.MustCompile(`(?i)\b(api[_-]?key|token|secret|password)\s*([:=])\s*(["'])(?:\\.|[^"'\r\n])*["']`)
	sanitizeSecretKVRe       = regexp.MustCompile(`(?i)\b(api[_-]?key|token|secret|password)\s*([:=])\s*[^\s"',;}\]]+`)
)

// SanitizeDeliverablesEvidenceText strips user home names, Bearer/Basic auth
// headers, short credentials, and JSON-escaped or plain secret values before
// saving or attaching V4-01 acceptance evidence.
func SanitizeDeliverablesEvidenceText(raw string) string {
	s := sanitizeWinUserPathRe.ReplaceAllString(raw, `<USER_HOME>`)
	s = sanitizeUnixUserPathRe.ReplaceAllString(s, `<USER_HOME>`)
	s = sanitizeAuthHeaderRe.ReplaceAllString(s, `$1 <REDACTED>`)
	s = sanitizeJSONEscSecretRe.ReplaceAllString(s, `${1}<REDACTED>${2}`)
	s = sanitizeJSONSecretRe.ReplaceAllString(s, `${1}<REDACTED>${2}`)
	s = sanitizeSecretKVQuotedRe.ReplaceAllString(s, `$1$2$3<REDACTED>$3`)
	s = sanitizeSecretKVRe.ReplaceAllString(s, `$1$2<REDACTED>`)
	return s
}

func sanitizeDeliverablesNavState(nav DeliverablesNavigationState) DeliverablesNavigationState {
	nav.ActiveTaskID = SanitizeDeliverablesEvidenceText(nav.ActiveTaskID)
	nav.ActiveDiffSessionID = SanitizeDeliverablesEvidenceText(nav.ActiveDiffSessionID)
	nav.FocusedControlID = SanitizeDeliverablesEvidenceText(nav.FocusedControlID)
	nav.ChatReturn.ChatDraft = SanitizeDeliverablesEvidenceText(nav.ChatReturn.ChatDraft)
	nav.KanbanReturn.SelectedTaskID = SanitizeDeliverablesEvidenceText(nav.KanbanReturn.SelectedTaskID)
	nav.KanbanReturn.KanbanFilterDraft = SanitizeDeliverablesEvidenceText(nav.KanbanReturn.KanbanFilterDraft)
	nav.KanbanReturn.FocusedCardElementID = SanitizeDeliverablesEvidenceText(nav.KanbanReturn.FocusedCardElementID)
	if len(nav.FocusableOrder) > 0 {
		cleanOrder := make([]string, len(nav.FocusableOrder))
		for i, id := range nav.FocusableOrder {
			cleanOrder[i] = SanitizeDeliverablesEvidenceText(id)
		}
		nav.FocusableOrder = cleanOrder
	}
	return nav
}

func sanitizeDeliverablesTrace(trace []UIInteractionTraceEntry) []UIInteractionTraceEntry {
	out := make([]UIInteractionTraceEntry, len(trace))
	for i, e := range trace {
		e.Event = SanitizeDeliverablesEvidenceText(e.Event)
		e.FocusedID = SanitizeDeliverablesEvidenceText(e.FocusedID)
		e.Note = SanitizeDeliverablesEvidenceText(e.Note)
		out[i] = e
	}
	return out
}

// SanitizedDeliverablesEvidence bundles the offline sanitized HTML, optional
// offline rendered PNG dimensions, interaction trace (narrow/keyboard/focus),
// and explicit D158 boundary note for V4-01 acceptance reporting.
type SanitizedDeliverablesEvidence struct {
	CapturedAt    time.Time                   `json:"captured_at"`
	ViewportWidth int                         `json:"viewport_width"`
	ViewportH     int                         `json:"viewport_height"`
	NarrowMode    bool                        `json:"narrow_mode"`
	SanitizedHTML string                      `json:"sanitized_html"`
	PNGPath       string                      `json:"png_path,omitempty"`
	PNGBytes      int                         `json:"png_bytes,omitempty"`
	NavState      DeliverablesNavigationState `json:"nav_state"`
	Trace         []UIInteractionTraceEntry   `json:"trace"`
	Boundary      P401VerificationBoundary    `json:"boundary"`
}

// CaptureSanitizedDeliverablesEvidence produces a secret-free offline HTML snapshot,
// optional offline PNG frame (rendered via mygo's pure-Go ui.Render at the current
// narrow or wide viewport), focus/keyboard trace, and D158 待实测 boundary report.
func (d *KanbanDeliverablesController) CaptureSanitizedDeliverablesEvidence(pngOutPath string) (SanitizedDeliverablesEvidence, error) {
	d.mu.RLock()
	htmlRaw := d.lastRenderHTML
	nav := d.nav
	nav.FocusableOrder = slices.Clone(d.nav.FocusableOrder)
	trace := make([]UIInteractionTraceEntry, len(d.trace))
	copy(trace, d.trace)
	d.mu.RUnlock()

	if htmlRaw == "" {
		htmlRaw = d.kanban.RenderHTML(false)
	}

	ev := SanitizedDeliverablesEvidence{
		CapturedAt:    d.now().UTC(),
		ViewportWidth: nav.ViewportWidth,
		ViewportH:     nav.ViewportHeight,
		NarrowMode:    nav.NarrowMode,
		SanitizedHTML: SanitizeDeliverablesEvidenceText(htmlRaw),
		NavState:      sanitizeDeliverablesNavState(nav),
		Trace:         sanitizeDeliverablesTrace(trace),
		Boundary:      BuildP401VerificationBoundary(),
	}

	if strings.TrimSpace(pngOutPath) != "" && d.kanban.state != nil {
		w := nav.ViewportWidth
		h := nav.ViewportHeight
		if w <= 0 {
			w = p401NarrowWidthPx
		}
		if h <= 0 {
			h = p401DefaultHeightPx
		}
		img := ui.Render(d.kanban.state.Render, w, h, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return SanitizedDeliverablesEvidence{}, fmt.Errorf("encode sanitized deliverables png: %w", err)
		}
		if dir := filepath.Dir(pngOutPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return SanitizedDeliverablesEvidence{}, err
			}
		}
		if err := os.WriteFile(pngOutPath, buf.Bytes(), 0o644); err != nil {
			return SanitizedDeliverablesEvidence{}, err
		}
		ev.PNGPath = pngOutPath
		ev.PNGBytes = buf.Len()
	}

	return ev, nil
}
