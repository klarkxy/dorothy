package ui

import (
	"fmt"
	"html"
	"strings"

	"dorothy/internal/model"
)

// RenderKanbanHTML renders the self-contained offline HTML view for Dorothy's
// built-in P2-16 Kanban system WebView App (Issue #18, tasks.md §2, apps.md §1).
//
// Security & architectural invariants:
//   - Strictly consumes sanitized KanbanCard projections (zero IPC addresses, tokens, or secrets).
//   - Every card is anchored by stable data-task-id and data-task-version attributes,
//     never by segment ID or title.
//   - Explicitly separates "正在请求取消" (cancelling), "已取消" (cancelled),
//     "打断转向中" (steering_interrupt), and "待核对" (needs_verification).
//   - Never fabricates percentage progress bars when Core has no reliable progress.
func RenderKanbanHTML(cards []KanbanCard, selectedTaskID string, filterDraft string, dark bool) string {
	return RenderKanbanDocument(cards, selectedTaskID, filterDraft, "", 0, "", dark)
}

// RenderKanbanDocument renders the self-contained offline HTML view for Dorothy's
// built-in P2-16 Kanban system WebView App with non-secret host binding metadata
// (data-view-id, data-nav-epoch, data-origin) so native WebView button clicks can
// dispatch through dorothyKanban.Dispatch without ever exposing ChannelToken or secrets.
func RenderKanbanDocument(cards []KanbanCard, selectedTaskID string, filterDraft string, viewID string, navEpoch uint64, origin string, dark bool) string {
	p := paletteFor(dark)
	sysTok := trustDomainTokensForPalette(TrustDomainSystem, p)
	selTok := selectionAccentTokensForPalette(p)
	themeAttr := "light"
	if dark {
		themeAttr = "dark"
	}

	bg := colorToCSS(p.Canvas)
	fg := colorToCSS(p.Text)
	cardBg := colorToCSS(p.Surface)
	surfaceAlt := colorToCSS(p.Surface2)
	muted := colorToCSS(p.Text2)
	subtle := colorToCSS(p.Text3)
	accent := colorToCSS(p.Accent)
	onAccent := colorToCSS(p.OnAccent)
	softAccent := colorToCSS(p.AccentSoft)
	onSoftAccent := colorToCSS(p.OnAccentSoft)
	border := colorToCSS(p.Line)
	borderStrong := colorToCSS(p.LineStrong)
	successBg := colorToCSS(p.SuccessSoft)
	successFg := colorToCSS(p.Success)
	warnBg := colorToCSS(p.WarningSoft)
	warnFg := colorToCSS(p.Warning)
	warnLine := colorToCSS(p.WarningLine)
	dangerBg := colorToCSS(p.DangerSoft)
	dangerFg := colorToCSS(p.Danger)
	trustBg := colorToCSS(sysTok.Background)
	trustFg := colorToCSS(sysTok.Foreground)
	selBar := colorToCSS(selTok.BarColor)

	var activeCards, controlCards, verifyCards, doneCards []KanbanCard
	for _, c := range cards {
		switch c.DisplayPhase {
		case KanbanPhaseCancelling, KanbanPhaseSteeringInterrupt:
			controlCards = append(controlCards, c)
		case KanbanPhaseNeedsVerification, KanbanPhaseWaitingJudge, KanbanPhaseBlocked, KanbanPhaseFailed:
			verifyCards = append(verifyCards, c)
		case KanbanPhaseCompleted, KanbanPhaseCancelled:
			doneCards = append(doneCards, c)
		default:
			activeCards = append(activeCards, c)
		}
	}

	var body strings.Builder
	body.WriteString(`<header class="kb-head">`)
	body.WriteString(`<div class="kb-kicker"><span>任务与交付物审阅</span><span class="badge-trust-system">系统 App · 本地可信</span></div>`)
	body.WriteString(`<h1>任务看板</h1>`)
	fmt.Fprintf(&body, `<p class="muted">共 %d 项任务 · 实时同步任务进度与交付物状态</p>`, len(cards))
	fmt.Fprintf(&body, `<div class="kb-summary-pills"><span class="pill pill-accent">进行中 %d</span><span class="pill pill-muted">待核对 %d</span><span class="pill pill-success">已完成 %d</span></div>`,
		len(activeCards)+len(controlCards), len(verifyCards), len(doneCards))
	if strings.TrimSpace(filterDraft) != "" {
		fmt.Fprintf(&body, `<div class="draft-note" data-local-draft="true">当前筛选：%s</div>`, html.EscapeString(filterDraft))
	}
	body.WriteString(`</header>`)

	if len(cards) == 0 {
		body.WriteString(`<div class="card empty">当前暂无任务。任务记录会持久保存，关闭或重新打开看板都不会丢失。</div>`)
	} else {
		renderKanbanSection(&body, "进行中与排队", "active", activeCards, selectedTaskID)
		renderKanbanSection(&body, "状态切换中（取消请求 / 转向中）", "control", controlCards, selectedTaskID)
		renderKanbanSection(&body, "待确认与异常", "verify", verifyCards, selectedTaskID)
		renderKanbanSection(&body, "已完成与已取消", "terminal", doneCards, selectedTaskID)
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'">
<title>Dorothy 任务看板</title>
<style>
  body { margin: 0; padding: 16px 20px; background: %s; color: %s; font: 13.5px/1.55 system-ui, -apple-system, sans-serif; font-variant-numeric: tabular-nums; }
  .kb-kicker { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: 12px; font-weight: 500; color: %s; margin-bottom: 4px; }
  .badge-trust-system { display: inline-flex; align-items: center; padding: 2px 9px; border-radius: 9999px; font-size: 11px; font-weight: 500; background: %s; color: %s; }
  h1 { font-size: 18px; margin: 0 0 4px 0; }
  h2 { font-size: 12.5px; color: %s; margin: 14px 0 8px 0; text-transform: uppercase; letter-spacing: 0.03em; }
  .muted { color: %s; font-size: 12px; margin: 0 0 8px 0; }
  .kb-summary-pills { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; margin: 6px 0 10px 0; }
  .pill { display: inline-flex; align-items: center; padding: 2px 9px; border-radius: 9999px; font-size: 11px; font-weight: 500; }
  .pill-accent { background: %s; color: %s; }
  .pill-muted { background: %s; color: %s; }
  .pill-success { background: %s; color: %s; }
  .draft-note { font-size: 12px; padding: 6px 10px; border-radius: 8px; border: 1px dashed %s; background: %s; color: %s; margin-bottom: 10px; }
  .card { background: %s; border: 1px solid %s; border-radius: 12px; padding: 12px 14px; margin-bottom: 10px; }
  .card.selected { border-color: %s; border-left: 3px solid %s; box-shadow: 0 0 0 1px %s; }
  .row { display: flex; justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap; }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 99px; font-size: 11px; font-weight: 600; background: %s; color: %s; }
  .badge.warn { background: %s; color: %s; border: 1px solid %s; }
  .badge.danger { background: %s; color: %s; }
  .badge.success { background: %s; color: %s; }
  .badge-ref { display: inline-flex; align-items: center; padding: 1px 8px; border-radius: 9999px; font-size: 11px; font-weight: 500; background: %s; color: %s; }
  .meta { font-size: 11.5px; color: %s; margin-top: 5px; }
  .workcopy-bar { display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap; margin-top: 8px; padding: 6px 10px; border-radius: 8px; background: %s; border: 1px solid %s; font: 11.5px/1.4 ui-monospace, SFMono-Regular, Consolas, monospace; color: %s; }
  .workcopy-tag { font-family: system-ui, -apple-system, sans-serif; font-size: 11px; font-weight: 500; padding: 1px 7px; border-radius: 9999px; background: %s; color: %s; }
  .reason { font-size: 12px; margin-top: 6px; padding: 6px 8px; border-radius: 8px; background: %s; color: %s; border: 1px solid %s; }
  .actions-wrap { margin-top: 8px; display: flex; flex-direction: column; gap: 6px; }
  .actions { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
  .kb-input { width: 100%%; box-sizing: border-box; margin-top: 7px; padding: 6px 9px; font: inherit; font-size: 12px; border-radius: 8px; border: 1px solid %s; background: %s; color: inherit; }
  .kb-feedback { display: none; margin: 0 0 10px 0; padding: 7px 10px; border-radius: 8px; font-size: 12px; border: 1px solid %s; background: %s; color: %s; }
  .kb-feedback.visible { display: block; }
  .kb-feedback.err { background: %s; color: %s; border-color: %s; }
  .kb-detail { margin: 0 0 10px 0; padding: 8px 10px; border-radius: 8px; font: 11.5px/1.45 ui-monospace, SFMono-Regular, Consolas, monospace; border: 1px solid %s; background: %s; color: %s; white-space: pre-wrap; word-break: break-word; max-height: 220px; overflow: auto; }
  button.act { font: inherit; font-size: 11.5px; padding: 4px 10px; border-radius: 8px; border: 1px solid %s; background: %s; color: inherit; cursor: pointer; }
  button.act:hover { border-color: %s; background: %s; color: %s; }
  button.act.act-primary { border-color: %s; background: %s; color: %s; font-weight: 500; }
  button.act.act-primary:hover { border-color: %s; background: %s; color: %s; }
  button.act.act-success { border-color: %s; background: %s; color: %s; }
  button.act.act-danger { border-color: %s; background: %s; color: %s; }
  details.more-actions { margin-top: 2px; }
  details.more-actions summary { display: inline-flex; align-items: center; gap: 4px; font-size: 11.5px; color: %s; cursor: pointer; user-select: none; padding: 2px 6px; border-radius: 6px; list-style: none; }
  details.more-actions summary::-webkit-details-marker { display: none; }
  details.more-actions summary::before { content: '▸'; font-size: 10px; display: inline-block; transition: transform 0.12s; }
  details.more-actions[open] summary::before { transform: rotate(90deg); }
  details.more-actions summary:hover { background: %s; color: %s; }
  .more-actions-list { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 6px; padding: 8px; border-radius: 8px; background: %s; border: 1px solid %s; }
</style>
</head>
<body data-system-app="system-board" data-offline="true" data-theme="%s" data-trust-domain="system" data-view-id="%s" data-nav-epoch="%d" data-origin="%s">
<div id="kb-feedback" class="kb-feedback" role="status" aria-live="polite"></div>
<pre id="kb-detail" class="kb-detail" hidden></pre>
<div id="doro-app-root">%s</div>
<script>
(function(){
  var textRequired = { steer_soft: true, steer_interrupt: true, master_message: true, report: true };
  var textConsumed = {
    steer_soft: true,
    steer_interrupt: true,
    master_message: true,
    report: true,
    release_segment: true,
    retry: true,
    takeover: true,
    cross_harness_takeover: true,
    takeover_segment: true,
    pause_segment: true
  };
  var feedbackEl = document.getElementById('kb-feedback');
  var detailEl = document.getElementById('kb-detail');
  var inFlight = {};
  function requestKey(taskId, action) {
    return (taskId || '') + ':' + (action || '');
  }
  function findCardInput(scope, taskId) {
    if (!scope || !taskId) return null;
    var nodes = scope.querySelectorAll('input[data-kanban-input]');
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute('data-kanban-input') === taskId) {
        return nodes[i];
      }
    }
    return null;
  }
  function applyInFlightButtons(scope) {
    if (!scope) return;
    var btns = scope.querySelectorAll('button[data-kanban-action]');
    for (var i = 0; i < btns.length; i++) {
      var k = requestKey(btns[i].getAttribute('data-task-id'), btns[i].getAttribute('data-kanban-action'));
      btns[i].disabled = Boolean(inFlight[k]);
    }
  }
  function showFeedback(text, isErr) {
    if (!feedbackEl) return;
    feedbackEl.textContent = text || '';
    feedbackEl.className = text ? (isErr ? 'kb-feedback visible err' : 'kb-feedback visible') : 'kb-feedback';
  }
  function formatDetail(action, data) {
    if (!data || typeof data !== 'object') return '';
    if (action === 'inspect' && data.task) {
      var lines = ['任务详情 · ' + (data.task.id || '') + ' (' + (data.task.status || '') + ' v' + (data.task.version || 0) + ')'];
      if (data.task.title) lines.push('标题: ' + data.task.title);
      if (data.task.progress_note) lines.push('进展: ' + data.task.progress_note);
      if (data.task.failure_reason) lines.push('失败原因: ' + data.task.failure_reason);
      var atts = Array.isArray(data.attempts) ? data.attempts : [];
      lines.push('尝试记录: ' + atts.length + ' 次');
      for (var i = 0; i < atts.length; i++) {
        lines.push('  #' + (i + 1) + ' ' + (atts[i].attempt_id || '') + ' [' + (atts[i].status || '') + '] ' + (atts[i].harness || '') + '/' + (atts[i].model || ''));
      }
      var stale = Array.isArray(data.stale_receipts) ? data.stale_receipts : [];
      if (stale.length) lines.push('已拒绝过期回执: ' + stale.length + ' 条');
      return lines.join('\n');
    }
    if ((action === 'view_segment' || action === 'inspect_segment') && data.segment) {
      var segLines = ['任务段 · ' + (data.segment.segment_id || '') + ' (' + (data.segment.status || '') + ', ctrl=' + (data.segment.controller || '') + ' v' + (data.segment.control_version || 0) + ')'];
      if (data.handoff && data.handoff.summary) segLines.push('交接摘要: ' + data.handoff.summary);
      var msgs = Array.isArray(data.messages) ? data.messages : [];
      segLines.push('消息数: ' + msgs.length);
      var start = msgs.length > 6 ? msgs.length - 6 : 0;
      for (var m = start; m < msgs.length; m++) {
        segLines.push('  [' + (msgs[m].speaker || '') + '] ' + (msgs[m].text || ''));
      }
      return segLines.join('\n');
    }
    return '';
  }
  // In-place live refresh hook called by KanbanApp / SidebarManager so Core
  // events never wipe active card text input, focus, caret, scrollY, or in-flight button locks.
  window.__dorothySystemApplyUpdate = function(nextBodyHTML, nextBoot) {
    var root = document.getElementById('doro-app-root');
    if (!root) return false;
    var savedScrollY = window.scrollY || 0;
    var activeEl = document.activeElement;
    var activeTaskId = activeEl && activeEl.getAttribute ? activeEl.getAttribute('data-kanban-input') : '';
    var activeVal = activeEl && ('value' in activeEl) ? activeEl.value : null;
    var selStart = activeEl && typeof activeEl.selectionStart === 'number' ? activeEl.selectionStart : null;
    var selEnd = activeEl && typeof activeEl.selectionEnd === 'number' ? activeEl.selectionEnd : null;
    var inputValues = {};
    var inputs = root.querySelectorAll('input[data-kanban-input]');
    for (var i = 0; i < inputs.length; i++) {
      var key = inputs[i].getAttribute('data-kanban-input') || ('idx:' + i);
      inputValues[key] = inputs[i].value || '';
    }
    var openMore = {};
    var moreNodes = root.querySelectorAll('details.more-actions[open]');
    for (var m = 0; m < moreNodes.length; m++) {
      var mkey = moreNodes[m].getAttribute('data-more-actions');
      if (mkey) openMore[mkey] = true;
    }
    if (nextBoot && document.body) {
      if (nextBoot.view_id) document.body.dataset.viewId = String(nextBoot.view_id);
      if (typeof nextBoot.nav_epoch === 'number') document.body.dataset.navEpoch = String(nextBoot.nav_epoch);
      if (nextBoot.origin) document.body.dataset.origin = String(nextBoot.origin);
    }
    root.innerHTML = nextBodyHTML;
    var newMore = root.querySelectorAll('details.more-actions[data-more-actions]');
    for (var n = 0; n < newMore.length; n++) {
      var nmkey = newMore[n].getAttribute('data-more-actions');
      if (nmkey && openMore[nmkey]) {
        newMore[n].setAttribute('open', '');
      }
    }
    var newInputs = root.querySelectorAll('input[data-kanban-input]');
    for (var j = 0; j < newInputs.length; j++) {
      var nkey = newInputs[j].getAttribute('data-kanban-input') || ('idx:' + j);
      if (Object.prototype.hasOwnProperty.call(inputValues, nkey)) {
        newInputs[j].value = inputValues[nkey];
      }
    }
    if (activeTaskId) {
      var restored = null;
      for (var k = 0; k < newInputs.length; k++) {
        if (newInputs[k].getAttribute('data-kanban-input') === activeTaskId) {
          restored = newInputs[k];
          break;
        }
      }
      if (restored) {
        if (activeVal !== null) restored.value = activeVal;
        if (typeof restored.focus === 'function') restored.focus();
        if (selStart !== null && selEnd !== null && typeof restored.setSelectionRange === 'function') {
          try { restored.setSelectionRange(selStart, selEnd); } catch (e) {}
        }
      }
    }
    applyInFlightButtons(root);
    try { window.scrollTo(0, savedScrollY); } catch (e) {}
    return true;
  };
  window.__dorothyKanbanDispatch = function(payload) {
    if (window.dorothyKanbanHost && typeof window.dorothyKanbanHost.postCommand === 'function') {
      return window.dorothyKanbanHost.postCommand(payload);
    }
    if (window.mygo && typeof window.mygo.call === 'function') {
      return window.mygo.call('dorothyKanban.Dispatch', JSON.stringify(payload));
    }
    return Promise.reject(new Error('kanban host bridge unavailable'));
  };
  document.addEventListener('click', function(ev) {
    var btn = ev.target && ev.target.closest ? ev.target.closest('button[data-kanban-action]') : null;
    if (!btn) return;
    var action = btn.getAttribute('data-kanban-action') || '';
    var taskId = btn.getAttribute('data-task-id') || '';
    var reqKey = requestKey(taskId, action);
    if (inFlight[reqKey]) return;
    var card = btn.closest ? btn.closest('article.card') : null;
    var input = card ? card.querySelector('input[data-kanban-input]') : null;
    var text = input ? (input.value || '').trim() : '';
    if (textRequired[action] && !text) {
      if (input) {
        input.setAttribute('aria-invalid', 'true');
        input.focus();
      }
      showFeedback('请先在卡片输入框中填写内容。', true);
      return;
    }
    var ds = document.body ? document.body.dataset : {};
    var payload = {
      view_id: ds.viewId || '',
      nav_epoch: Number(ds.navEpoch || '0') || 0,
      origin: ds.origin || '',
      action: action,
      task_id: taskId,
      expected_version: Number(btn.getAttribute('data-task-version') || '0') || undefined,
      expected_control_version: Number(btn.getAttribute('data-control-version') || '0') || undefined
    };
    var usedText = Boolean(text && textConsumed[action]);
    if (usedText) {
      payload.text = text;
    }
    inFlight[reqKey] = true;
    applyInFlightButtons(document.getElementById('doro-app-root') || document);
    Promise.resolve(window.__dorothyKanbanDispatch(payload)).then(function(raw) {
      delete inFlight[reqKey];
      var root = document.getElementById('doro-app-root') || document;
      applyInFlightButtons(root);
      var parsed = raw;
      if (typeof raw === 'string') {
        try { parsed = JSON.parse(raw); } catch (e) { parsed = { ok: true, data: raw }; }
      }
      if (parsed && parsed.ok === false) {
        showFeedback('操作未完成：' + (parsed.error || '请求被拒绝'), true);
        return;
      }
      if (usedText) {
        var liveInput = findCardInput(root, taskId) || input;
        if (liveInput && (liveInput.value || '').trim() === text) {
          liveInput.value = '';
          liveInput.removeAttribute('aria-invalid');
        }
      }
      var data = parsed && typeof parsed === 'object' && ('data' in parsed) ? parsed.data : parsed;
      var detail = formatDetail(action, data);
      if (detailEl) {
        if (detail) {
          detailEl.textContent = detail;
          detailEl.hidden = false;
        } else if (action !== 'select') {
          detailEl.hidden = true;
        }
      }
      showFeedback('已完成操作：' + action + (taskId ? ' (' + taskId + ')' : ''), false);
    }).catch(function(err) {
      delete inFlight[reqKey];
      applyInFlightButtons(document.getElementById('doro-app-root') || document);
      var msg = (err && err.message) ? err.message : String(err || '未知错误');
      showFeedback('操作失败：' + msg, true);
    });
  });
})();
</script>
</body>
</html>`,
		bg, fg,
		accent,
		trustBg, trustFg,
		muted,
		muted,
		softAccent, onSoftAccent,
		surfaceAlt, muted,
		successBg, successFg,
		borderStrong, surfaceAlt, subtle,
		cardBg, border,
		accent, selBar, accent,
		accent, onAccent,
		warnBg, warnFg, warnLine,
		dangerBg, dangerFg,
		successBg, successFg,
		softAccent, onSoftAccent,
		muted,
		surfaceAlt, border, muted,
		softAccent, onSoftAccent,
		warnBg, warnFg, warnLine,
		borderStrong, bg,
		border, cardBg, fg,
		dangerBg, dangerFg, dangerFg,
		border, cardBg, fg,
		borderStrong, cardBg,
		accent, softAccent, onSoftAccent,
		accent, softAccent, onSoftAccent,
		accent, accent, onAccent,
		successFg, successBg, successFg,
		dangerFg, dangerBg, dangerFg,
		muted,
		surfaceAlt, fg,
		surfaceAlt, border,
		themeAttr,
		html.EscapeString(viewID),
		navEpoch,
		html.EscapeString(origin),
		body.String(),
	)
}

func renderKanbanSection(b *strings.Builder, heading, sectionKey string, cards []KanbanCard, selectedTaskID string) {
	if len(cards) == 0 {
		return
	}
	fmt.Fprintf(b, `<section data-section="%s"><h2>%s（%d）</h2>`, html.EscapeString(sectionKey), html.EscapeString(heading), len(cards))
	for _, c := range cards {
		selClass := ""
		if c.TaskID == selectedTaskID {
			selClass = " selected"
		}
		badgeClass := "badge"
		switch c.DisplayPhase {
		case KanbanPhaseCancelling, KanbanPhaseSteeringInterrupt, KanbanPhaseNeedsVerification, KanbanPhaseWaitingJudge:
			badgeClass = "badge warn"
		case KanbanPhaseBlocked, KanbanPhaseFailed, KanbanPhaseCancelled:
			badgeClass = "badge danger"
		case KanbanPhaseCompleted:
			badgeClass = "badge success"
		}

		fmt.Fprintf(b, `<article class="card%s" data-task-id="%s" data-task-version="%d" data-phase="%s" data-controller="%s" data-control-version="%d">`,
			selClass,
			html.EscapeString(c.TaskID),
			c.Version,
			html.EscapeString(string(c.DisplayPhase)),
			html.EscapeString(c.Controller),
			c.ControlVersion,
		)
		refBadge := ""
		if c.TaskID == selectedTaskID {
			refBadge = `<span class="badge-ref">已引用</span>`
		}
		fmt.Fprintf(b, `<div class="row"><strong>%s</strong><div class="row">%s<span class="%s">%s</span></div></div>`,
			html.EscapeString(c.Title),
			refBadge,
			badgeClass,
			html.EscapeString(c.StatusLabelZH),
		)

		var metaParts []string
		metaParts = append(metaParts, "ID: "+c.TaskID)
		metaParts = append(metaParts, fmt.Sprintf("v%d", c.Version))
		if c.Kind == model.TaskKindExternalWorkflow && c.ExternalDisplayRef != "" {
			extInfo := "外部 " + c.ExternalDisplayRef
			if c.ExternalRef != nil && c.ExternalRef.Offline {
				extInfo += "（离线 · 保留最后核对状态）"
			}
			metaParts = append(metaParts, extInfo)
		} else {
			if c.Controller != "" {
				if c.TakenOver {
					metaParts = append(metaParts, "已接管: "+c.Controller)
				} else {
					metaParts = append(metaParts, "负责: "+c.Controller)
				}
			}
			if c.ActiveSegmentID != "" && c.WorktreePath == "" {
				metaParts = append(metaParts, "段: "+c.ActiveSegmentID)
			}
		}
		if c.Harness != "" || c.Model != "" {
			metaParts = append(metaParts, fmt.Sprintf("底座: %s/%s", c.Harness, c.Model))
		}
		if c.AttemptCount > 0 || c.ActiveAttemptID != "" {
			attemptCount := maxIntKanban(c.AttemptCount, len(c.Attempts))
			if c.CumulativeRetries > 0 {
				metaParts = append(metaParts, fmt.Sprintf("第 %d 次尝试（重试 %d 次）", attemptCount, c.CumulativeRetries))
			} else {
				metaParts = append(metaParts, fmt.Sprintf("第 %d 次尝试", attemptCount))
			}
		}
		fmt.Fprintf(b, `<div class="meta">%s</div>`, html.EscapeString(strings.Join(metaParts, " · ")))

		if c.WorktreePath != "" {
			segMeta := ""
			if c.ActiveSegmentID != "" {
				segMeta = " · 段 " + c.ActiveSegmentID
			}
			fmt.Fprintf(b, `<div class="workcopy-bar" data-workcopy-bar="true"><span>工作副本 · %s%s</span><span class="workcopy-tag">隔离工作副本</span></div>`,
				html.EscapeString(c.WorktreePath),
				html.EscapeString(segMeta),
			)
		}

		if c.Evidence != "" || c.ProgressNote != "" || c.HandoffRef != "" {
			var evParts []string
			if c.ProgressNote != "" {
				evParts = append(evParts, "进展: "+c.ProgressNote)
			}
			if c.Evidence != "" {
				evParts = append(evParts, "证据: "+c.Evidence)
			}
			if c.HandoffRef != "" {
				evParts = append(evParts, "交接: "+c.HandoffRef)
			}
			fmt.Fprintf(b, `<div class="meta">%s</div>`, html.EscapeString(strings.Join(evParts, " · ")))
		}

		if c.ConfirmPending {
			b.WriteString(`<div class="reason">正在等待取消确认，收到明确结果后会更新状态。</div>`)
		} else if c.SteeringInterrupt {
			b.WriteString(`<div class="reason">正在切换方向，当前步骤中止后会继续执行新要求。</div>`)
		} else if c.NeedsVerification || c.VerificationReason != "" || c.WaitingReason != "" || c.FailureReason != "" {
			reason := firstNonEmptyKanban(c.VerificationReason, c.WaitingReason, c.FailureReason)
			fmt.Fprintf(b, `<div class="reason">原因：%s</div>`, html.EscapeString(reason))
		}

		staleTotal := len(c.StaleReceipts) + len(c.LocalStaleReceipts)
		if staleTotal > 0 {
			fmt.Fprintf(b, `<div class="meta">已拒绝过期回执：%d 条</div>`, staleTotal)
		}

		allActions := append(append([]string{"select", "open_deliverables"}, c.AvailableActions...), c.SegmentActions...)
		if cardNeedsTextInput(allActions) {
			fmt.Fprintf(b, `<input type="text" class="kb-input" data-kanban-input="%s" placeholder="输入进展说明、直接留言或引导内容…">`, html.EscapeString(c.TaskID))
		}
		primaryActions, secondaryActions := partitionKanbanActions(allActions)
		if len(primaryActions) > 0 || len(secondaryActions) > 0 {
			b.WriteString(`<div class="actions-wrap">`)
			if len(primaryActions) > 0 {
				b.WriteString(`<div class="actions">`)
				for _, act := range primaryActions {
					renderKanbanActionButton(b, c, act)
				}
				b.WriteString(`</div>`)
			}
			if len(secondaryActions) > 0 {
				fmt.Fprintf(b, `<details class="more-actions" data-more-actions="%s"><summary>更多控制</summary><div class="more-actions-list">`, html.EscapeString(c.TaskID))
				for _, act := range secondaryActions {
					renderKanbanActionButton(b, c, act)
				}
				b.WriteString(`</div></details>`)
			}
			b.WriteString(`</div>`)
		}
		b.WriteString(`</article>`)
	}
	b.WriteString(`</section>`)
}

// KanbanCardSummary builds a concise, secret-free single-line text representation
// of a KanbanCard for degraded native fallback or accessibility display (V2-44).
func KanbanCardSummary(c KanbanCard) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("[%s] %s (%s, v%d)", c.TaskID, c.Title, c.StatusLabelZH, c.Version))
	if c.ExternalDisplayRef != "" {
		parts = append(parts, "外部="+c.ExternalDisplayRef)
	}
	if c.Controller != "" {
		parts = append(parts, fmt.Sprintf("控制者=%s(v%d)", c.Controller, c.ControlVersion))
	}
	if c.ActiveSegmentID != "" {
		parts = append(parts, "段="+c.ActiveSegmentID)
	}
	if c.AttemptCount > 0 {
		parts = append(parts, fmt.Sprintf("尝试=%d", c.AttemptCount))
	}
	return strings.Join(parts, " · ")
}

func kanbanActionLabelZH(action string) string {
	switch action {
	case "select":
		return "选中卡片"
	case "open_deliverables":
		return "差异与交付物"
	case "inspect":
		return "查看详情"
	case "cancel":
		return "取消任务"
	case "verify":
		return "核对结果"
	case "refresh":
		return "刷新状态"
	case "retry":
		return "原组合重试"
	case "takeover":
		return "跨底座接手"
	case "report":
		return "汇报进展"
	case "complete":
		return "确认完成"
	case "view_segment":
		return "查看分叉段"
	case "takeover_segment":
		return "接管分叉段"
	case "release_segment":
		return "交还控制权"
	case "master_message":
		return "直接留言"
	case "steer_soft":
		return "软插话引导"
	case "steer_interrupt":
		return "打断转向"
	case "pause_segment":
		return "暂停分叉段"
	case "resume_segment":
		return "恢复分叉段"
	default:
		return action
	}
}

func renderKanbanActionButton(b *strings.Builder, c KanbanCard, act string) {
	cls := "act"
	switch act {
	case "open_deliverables":
		cls = "act act-primary"
	case "complete":
		cls = "act act-success"
	case "cancel":
		cls = "act act-danger"
	}
	fmt.Fprintf(b, `<button type="button" class="%s" data-kanban-action="%s" data-task-id="%s" data-task-version="%d" data-control-version="%d">%s</button>`,
		cls,
		html.EscapeString(act),
		html.EscapeString(c.TaskID),
		c.Version,
		c.ControlVersion,
		html.EscapeString(kanbanActionLabelZH(act)),
	)
}

func partitionKanbanActions(actions []string) (primary, secondary []string) {
	seen := make(map[string]bool, len(actions))
	unique := make([]string, 0, len(actions))
	for _, act := range actions {
		if act == "" || seen[act] {
			continue
		}
		seen[act] = true
		unique = append(unique, act)
	}

	primaryOrder := []string{
		"open_deliverables",
		"verify",
		"report",
		"complete",
		"retry",
		"refresh",
		"inspect",
		"cancel",
	}
	isPrimary := make(map[string]bool, len(primaryOrder))
	for _, p := range primaryOrder {
		isPrimary[p] = true
		if seen[p] {
			primary = append(primary, p)
		}
	}

	hasSelect := false
	for _, act := range unique {
		if isPrimary[act] {
			continue
		}
		if act == "select" {
			hasSelect = true
			continue
		}
		secondary = append(secondary, act)
	}
	if hasSelect {
		secondary = append(secondary, "select")
	}
	return primary, secondary
}

func cardNeedsTextInput(actions []string) bool {
	for _, act := range actions {
		switch act {
		case "steer_soft", "steer_interrupt", "master_message", "report":
			return true
		}
	}
	return false
}

func maxIntKanban(a, b int) int {
	if a >= b {
		return a
	}
	return b
}
