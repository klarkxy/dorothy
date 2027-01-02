package ui

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"

	"dorothy/internal/model"
)

// RenderSystemAppHTML renders a completely offline, zero-network-dependency
// interactive local HTML document for one of Dorothy's built-in system WebView
// Apps (Settings, Memory, Schedule, or Board), aligned with Issue #90 Stage A
// dual-theme tokens ("玫瑰与信笺" Light & "夜樱与梅紫" Dark), 3-tier trust badges,
// and accessible white-dot role="switch" controls.
//
// Security & isolation invariants:
//   - Offline CSP: default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:;
//   - Interactive forms/buttons/switches dispatch strictly through window.mygo.call("dorothySystem.Dispatch", ...)
//     with the view's host-bound SystemViewBootstrap (ViewID, NavEpoch, Origin, ChannelToken).
//   - Strictly omits IPC endpoints, bearer tokens, raw credentials, and internal ACP session IDs (V2-07, V2-43, V2-44).
func RenderSystemAppHTML(appID string, proj SystemAppProjection, dark bool) string {
	spec, ok := LookupSystemAppSpec(appID)
	title := appID
	if ok {
		title = spec.Title
	}

	fontSize := proj.Base.FontSize
	fontFamily := proj.Base.FontFamily
	if proj.ConfigView != nil {
		if proj.ConfigView.FontSize > 0 {
			fontSize = proj.ConfigView.FontSize
		}
		if proj.ConfigView.FontFamily != "" {
			fontFamily = proj.ConfigView.FontFamily
		}
	}

	var body strings.Builder
	switch appID {
	case SystemAppSettingsID:
		renderSystemSettingsBody(&body, proj)
	case SystemAppMemoryID:
		renderSystemMemoryBody(&body, proj)
	case SystemAppScheduleID:
		renderSystemScheduleBody(&body, proj)
	case SystemAppBoardID:
		renderSystemBoardBody(&body, proj)
	default:
		fmt.Fprintf(&body, `<div class="page-header"><div><div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span></div><h1 class="page-title">%s</h1><p class="muted">内置系统 App 视图</p></div></div>`, html.EscapeString(title))
	}

	bootJSON := "null"
	if proj.ViewBootstrap != nil {
		if raw, err := json.Marshal(proj.ViewBootstrap); err == nil {
			// Escape "</" to prevent any accidental script-tag breakout.
			bootJSON = strings.ReplaceAll(string(raw), "</", `<\/`)
		}
	}

	themeAttr := "light"
	if dark {
		themeAttr = "dark"
	}
	themeVars := buildSystemAppThemeVars(dark, fontSize, fontFamily)
	// Embed theme/font variables inside #doro-app-root so in-place DOM refreshes
	// (which replace only #doro-app-root) live-update #doro-theme-vars & body[data-theme].
	rootContent := fmt.Sprintf(`<div id="doro-theme-sync" hidden data-theme="%s" data-css-vars="%s"></div>`,
		themeAttr,
		html.EscapeString(themeVars),
	) + body.String()

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:;">
<title>Dorothy 系统 App - %s</title>
<style id="doro-theme-vars">%s</style>
<style id="doro-base-styles">%s</style>
</head>
<body data-system-app="%s" data-offline="true" data-theme="%s" data-trust-domain="system">
<div id="doro-feedback" class="status-banner" role="status" aria-live="polite"></div>
<div id="doro-app-root">%s</div>
<script>
(function() {
  var boot = %s;
  window.__dorothySystemView = boot;
  var feedback = document.getElementById("doro-feedback");
  function showFeedback(text, isErr) {
    if (!feedback) return;
    feedback.textContent = text;
    feedback.className = isErr ? "status-banner visible warn" : "status-banner visible";
  }
  function pad2(n) { return n < 10 ? "0" + n : String(n); }
  function formatLocalTimes(scope) {
    var container = scope || document;
    var nodes = container.querySelectorAll("time[data-doro-local-time]");
    for (var i = 0; i < nodes.length; i++) {
      var raw = nodes[i].getAttribute("data-doro-local-time") || "";
      if (!raw) continue;
      var dt = new Date(raw);
      if (isNaN(dt.getTime())) continue;
      nodes[i].textContent = dt.getFullYear() + "-" + pad2(dt.getMonth() + 1) + "-" + pad2(dt.getDate()) + " " + pad2(dt.getHours()) + ":" + pad2(dt.getMinutes());
    }
  }
  function syncTabListPanels(list) {
    if (!list) return;
    var tabs = list.querySelectorAll('[role="tab"]');
    for (var i = 0; i < tabs.length; i++) {
      var isActive = tabs[i].getAttribute("aria-selected") === "true";
      tabs[i].setAttribute("tabindex", isActive ? "0" : "-1");
      var ctrlID = tabs[i].getAttribute("aria-controls") || "";
      var panel = ctrlID ? document.getElementById(ctrlID) : null;
      if (panel) {
        panel.hidden = !isActive;
      }
    }
  }
  function syncAllTabLists(scope) {
    var container = scope || document;
    var lists = container.querySelectorAll('[role="tablist"]');
    for (var i = 0; i < lists.length; i++) {
      syncTabListPanels(lists[i]);
    }
  }
  var pendingReminderDraft = null;
  function serializeReminderDraft(form) {
    if (!form) return "";
    var textEl = form.elements && form.elements.namedItem ? form.elements.namedItem("text") : null;
    var replyEl = form.elements && form.elements.namedItem ? form.elements.namedItem("unless_reply") : null;
    var text = textEl ? String(textEl.value || "") : "";
    var reply = replyEl ? String(replyEl.value || "") : "";
    return text || reply ? "reminder-v1:" + JSON.stringify({text: text, unless_reply: reply}) : "";
  }
  function revealTabPanelForElement(el) {
    if (!el || typeof el.closest !== "function") return;
    var panel = el.closest('[role="tabpanel"]');
    if (!panel || !panel.id) return;
    var tab = document.querySelector('[role="tab"][aria-controls="' + panel.id.replace(/"/g, '\\"') + '"]');
    if (!tab) return;
    var list = tab.closest('[role="tablist"]');
    if (!list) return;
    var tabs = list.querySelectorAll('[role="tab"]');
    for (var i = 0; i < tabs.length; i++) {
      var active = tabs[i] === tab;
      tabs[i].setAttribute("aria-selected", active ? "true" : "false");
      tabs[i].setAttribute("tabindex", active ? "0" : "-1");
    }
  }
  function restoreDraftAndScroll(b) {
    if (!b) return;
    var hydratedEl = null;
    if (b.local_draft) {
      var reminder = document.querySelector('form[data-doro-form="reminder.add"]');
      var draftEl = document.querySelector("[data-doro-draft]");
      if (reminder && b.local_draft.indexOf("reminder-v1:") === 0) {
        try {
          var pair = JSON.parse(b.local_draft.slice("reminder-v1:".length));
          if (typeof pair.text === "string" && typeof pair.unless_reply === "string") {
            var remText = reminder.elements.namedItem("text");
            var remReply = reminder.elements.namedItem("unless_reply");
            if (remText) { remText.value = pair.text; hydratedEl = remText; }
            if (remReply) { remReply.value = pair.unless_reply; if (!hydratedEl) hydratedEl = remReply; }
          } else if (draftEl) { draftEl.value = b.local_draft; hydratedEl = draftEl; }
        } catch (_) { if (draftEl) { draftEl.value = b.local_draft; hydratedEl = draftEl; } }
      } else if (draftEl && "value" in draftEl) {
        draftEl.value = b.local_draft;
        hydratedEl = draftEl;
      }
    }
    if (hydratedEl) {
      revealTabPanelForElement(hydratedEl);
    }
    if (typeof b.scroll_y === "number" && b.scroll_y > 0) {
      try { window.scrollTo(0, b.scroll_y); } catch (e) {}
    }
  }
  restoreDraftAndScroll(boot);
  formatLocalTimes(document);
  syncAllTabLists(document);

  // In-place live refresh hook called by SidebarManager.RefreshOpenSystemViews
  // so Core state updates never wipe active typing, focus, caret, or scroll.
  window.__dorothySystemApplyUpdate = function(nextBodyHTML, nextBoot) {
    var root = document.getElementById("doro-app-root");
    if (!root) return false;
    var savedScrollY = window.scrollY || 0;
    var hostClearedDraft = Boolean(pendingReminderDraft && boot && boot.local_draft === pendingReminderDraft && nextBoot && !nextBoot.local_draft);
    var activeEl = document.activeElement;
    var activeIsDraft = Boolean(activeEl && activeEl.hasAttribute && activeEl.hasAttribute("data-doro-draft"));
    var activeName = activeEl && activeEl.getAttribute ? activeEl.getAttribute("name") : "";
    var activeID = activeEl && activeEl.getAttribute ? activeEl.getAttribute("id") : "";
    var activeVal = activeEl && ("value" in activeEl) ? activeEl.value : null;
    var selStart = activeEl && typeof activeEl.selectionStart === "number" ? activeEl.selectionStart : null;
    var selEnd = activeEl && typeof activeEl.selectionEnd === "number" ? activeEl.selectionEnd : null;
    var draftValues = {};
    if (!hostClearedDraft) {
      var draftNodes = root.querySelectorAll("[data-doro-draft]");
      for (var i = 0; i < draftNodes.length; i++) {
        var dn = draftNodes[i];
        var key = dn.getAttribute("name") || ("idx:" + i);
        if ("value" in dn) draftValues[key] = dn.value;
      }
    }
    var activeTabIDs = [];
    var selTabs = root.querySelectorAll('[role="tab"][aria-selected="true"]');
    for (var t = 0; t < selTabs.length; t++) {
      if (selTabs[t].id) activeTabIDs.push(selTabs[t].id);
    }
    var openDetailsKeys = [];
    var openDetails = root.querySelectorAll("details[open][data-doro-details]");
    for (var d = 0; d < openDetails.length; d++) {
      var dk = openDetails[d].getAttribute("data-doro-details");
      if (dk) openDetailsKeys.push(dk);
    }
    if (nextBoot) {
      boot = nextBoot;
      window.__dorothySystemView = boot;
    }
    root.innerHTML = nextBodyHTML;
    var themeSync = root.querySelector("#doro-theme-sync");
    if (themeSync) {
      var nextTheme = themeSync.getAttribute("data-theme");
      if (nextTheme && document.body) {
        document.body.setAttribute("data-theme", nextTheme);
      }
      var nextVars = themeSync.getAttribute("data-css-vars");
      var styleEl = document.getElementById("doro-theme-vars");
      if (styleEl && nextVars) {
        styleEl.textContent = nextVars;
      }
    }
    for (var ti = 0; ti < activeTabIDs.length; ti++) {
      var savedTab = document.getElementById(activeTabIDs[ti]);
      if (savedTab && root.contains(savedTab)) {
        var tabList = savedTab.closest('[role="tablist"]');
        if (tabList) {
          var siblings = tabList.querySelectorAll('[role="tab"]');
          for (var si = 0; si < siblings.length; si++) {
            var isCur = siblings[si] === savedTab;
            siblings[si].setAttribute("aria-selected", isCur ? "true" : "false");
            siblings[si].setAttribute("tabindex", isCur ? "0" : "-1");
          }
          syncTabListPanels(tabList);
        }
      }
    }
    syncAllTabLists(root);
    for (var od = 0; od < openDetailsKeys.length; od++) {
      var dEl = root.querySelector('details[data-doro-details="' + openDetailsKeys[od].replace(/"/g, '\\"') + '"]');
      if (dEl) dEl.open = true;
    }
    formatLocalTimes(root);
    if (!hostClearedDraft) {
      var newDraftNodes = root.querySelectorAll("[data-doro-draft]");
      for (var j = 0; j < newDraftNodes.length; j++) {
        var ndn = newDraftNodes[j];
        var nkey = ndn.getAttribute("name") || ("idx:" + j);
        if (Object.prototype.hasOwnProperty.call(draftValues, nkey) && "value" in ndn) {
          ndn.value = draftValues[nkey];
        }
      }
    }
    var restored = null;
    if (activeName) {
      restored = root.querySelector('[name="' + activeName.replace(/"/g, '\\"') + '"]');
    } else if (activeID) {
      restored = document.getElementById(activeID);
    }
    if (restored) {
      if (!(hostClearedDraft && activeIsDraft) && activeVal !== null && "value" in restored) restored.value = activeVal;
      if (typeof restored.focus === "function") restored.focus();
      if (!(hostClearedDraft && activeIsDraft) && selStart !== null && selEnd !== null && typeof restored.setSelectionRange === "function") {
        try { restored.setSelectionRange(selStart, selEnd); } catch (e) {}
      }
    }
    try { window.scrollTo(0, savedScrollY); } catch (e) {}
    return true;
  };

  function renderReplyFeedback(envelope, parsed) {
    if (!parsed) return;
    var kind = (envelope && envelope.kind) || parsed.kind || "action";
    if (kind === "local_draft") {
      if (!parsed.ok) {
        showFeedback("草稿暂存失败：" + (parsed.error || "通道未就绪"), true);
      }
      return;
    }
    if (kind === "verify_agreement") {
      var prov = parsed.provenance;
      if (parsed.ok && prov && prov.verified) {
        showFeedback("原话核验通过（" + (prov.source_msg_id || "") + "）：" + (prov.original_text || ""), false);
      } else {
        var reason = (prov && prov.failure_reason) || parsed.error || "未能核验为主人原话";
        showFeedback("原话核验未通过：" + reason, true);
      }
      return;
    }
    if (parsed.ok && ((envelope && envelope.action === "reflex.test_run") || parsed.action === "reflex.test_run")) {
      var d = parsed.data || {};
      var msg = "试跑完成 · 命中=" + String(Boolean(d.eligible)) + " · 授权=" + String(d.auth_ok !== false);
      if (d.skip_reason) msg += " · 原因：" + d.skip_reason;
      showFeedback(msg, false);
      return;
    }
    if (parsed.ok) {
      showFeedback("已确认 · " + (parsed.effective || "immediate") + (parsed.source ? " · 来源 " + parsed.source : ""), false);
    } else {
      showFeedback("操作未提交：" + (parsed.error || "请求被拒绝"), true);
    }
  }

  async function invokeHost(envelope) {
    if (!boot || !boot.view_id || !boot.channel_token) {
      showFeedback("视图尚未绑定有效通道，请刷新重试。", true);
      return { ok: false, error: "channel_not_bound" };
    }
    var payload = Object.assign({
      view_id: boot.view_id,
      nav_epoch: boot.nav_epoch,
      origin: boot.origin,
      channel_token: boot.channel_token
    }, envelope);
    var raw = JSON.stringify(payload);
    if (window.mygo && typeof window.mygo.call === "function") {
      try {
        var resStr = await window.mygo.call("dorothySystem.Dispatch", raw);
        var parsed = typeof resStr === "string" ? JSON.parse(resStr) : resStr;
        renderReplyFeedback(envelope, parsed);
        return parsed;
      } catch (err) {
        var msg = (err && err.message) ? err.message : String(err);
        showFeedback("操作未提交：" + msg, true);
        return { ok: false, error: msg };
      }
    }
    if (window.__dorothySystemBridge && typeof window.__dorothySystemBridge.dispatch === "function") {
      var bRes = await window.__dorothySystemBridge.dispatch(raw);
      renderReplyFeedback(envelope, bRes);
      return bRes;
    }
    showFeedback("当前预览环境未挂载原生桥接。", true);
    return { ok: false, error: "no_bridge" };
  }
  window.__dorothySystemInvoke = invokeHost;

  document.addEventListener("click", function(ev) {
    var sw = ev.target && ev.target.closest ? ev.target.closest('[role="switch"][data-doro-switch-action]') : null;
    if (sw) {
      ev.preventDefault();
      if (sw.disabled || sw.getAttribute("aria-disabled") === "true") return;
      var cur = sw.getAttribute("aria-checked") === "true";
      var next = !cur;
      var swAction = sw.getAttribute("data-doro-switch-action") || "";
      var env = null;
      if (swAction === "model.policy.set") {
        var hid = sw.getAttribute("data-doro-harness") || "";
        var mid = sw.getAttribute("data-doro-model") || "";
        var field = sw.getAttribute("data-doro-switch-field") || "allow_use";
        var params = { harness_id: hid, model_id: mid };
        params[field] = next;
        env = { kind: "action", action: "model.policy.set", target_id: hid, params: params };
      } else {
        var onAct = sw.getAttribute("data-doro-switch-on") || "";
        var offAct = sw.getAttribute("data-doro-switch-off") || "";
        var act = next ? onAct : offAct;
        if (!act) return;
        env = { kind: "action", action: act, target_id: sw.getAttribute("data-doro-target") || "" };
      }
      var swVer = sw.getAttribute("data-doro-expected-version");
      if (swVer) env.expected_version = parseInt(swVer, 10);
      invokeHost(env).then(function(res) {
        if (res && res.ok === true) {
          sw.setAttribute("aria-checked", next ? "true" : "false");
          var pair = sw.closest(".switch-pair");
          if (pair) {
            var lbl = pair.querySelector("[data-doro-switch-state-label]");
            if (lbl) lbl.textContent = next ? "已启用" : "已暂停";
          }
        }
      });
      return;
    }

    var tab = ev.target && ev.target.closest ? ev.target.closest('[role="tab"][data-doro-tab-target]') : null;
    if (tab) {
      ev.preventDefault();
      activateTab(tab);
      return;
    }

    var btn = ev.target && ev.target.closest ? ev.target.closest("[data-doro-action]") : null;
    if (!btn) return;
    ev.preventDefault();
    if (btn.disabled || btn.getAttribute("aria-disabled") === "true") return;
    var kind = btn.getAttribute("data-doro-kind") || "action";
    var action = btn.getAttribute("data-doro-action") || "";
    var targetId = btn.getAttribute("data-doro-target") || "";
    var paramsRaw = btn.getAttribute("data-doro-params");
    var env = { kind: kind, action: action, target_id: targetId };
    if (paramsRaw) {
      try { env.params = JSON.parse(paramsRaw); } catch (e) {}
    }
    var srcMsg = btn.getAttribute("data-doro-source-msg");
    if (srcMsg) env.source_msg_id = srcMsg;
    var expVer = btn.getAttribute("data-doro-expected-version");
    if (expVer) env.expected_version = parseInt(expVer, 10);
    invokeHost(env);
  });

  document.addEventListener("submit", function(ev) {
    var form = ev.target && ev.target.closest ? ev.target.closest("form[data-doro-form]") : null;
    if (!form) return;
    ev.preventDefault();
    var kind = form.getAttribute("data-doro-kind") || "action";
    var action = form.getAttribute("data-doro-form") || "";
    var targetId = form.getAttribute("data-doro-target") || "";
    var fd = new FormData(form);
    if (kind === "protected_secret") {
      var sk = String(fd.get("secret_key") || "").trim();
      var sv = String(fd.get("secret_value") || "");
      invokeHost({ kind: "protected_secret", secret_key: sk, secret_value: sv }).then(function(res) {
        if (res && res.ok === true) {
          var pw = form.querySelector('input[type="password"]');
          if (pw) pw.value = "";
        }
      });
      return;
    }
    var params = {};
    fd.forEach(function(val, key) {
      if (key === "_expected_version" || key === "_user_draft") return;
      var s = String(val);
      var fieldEl = form.elements && form.elements.namedItem ? form.elements.namedItem(key) : null;
      var allowEmpty = Boolean(fieldEl && fieldEl.getAttribute && fieldEl.getAttribute("data-doro-allow-empty") === "1");
      if (s === "" && !allowEmpty) return;
      if (key === "font_size") {
        params[key] = parseInt(s, 10);
      } else {
        params[key] = s;
      }
    });
    var env = { kind: kind, action: action, target_id: targetId, params: params };
    var expVal = fd.get("_expected_version");
    if (expVal) env.expected_version = parseInt(String(expVal), 10);
    var draftVal = fd.get("_user_draft");
    if (draftVal) env.user_draft = String(draftVal);
    var isReminderAdd = action === "reminder.add";
    var submittedDraftSnap = null;
    var submittedDraftSerialized = "";
    if (isReminderAdd) {
      submittedDraftSnap = {};
      var snapNodes = form.querySelectorAll("[data-doro-draft]");
      for (var si = 0; si < snapNodes.length; si++) {
        var sKey = snapNodes[si].getAttribute("name") || ("idx:" + si);
        if ("value" in snapNodes[si]) submittedDraftSnap[sKey] = String(snapNodes[si].value || "");
      }
      submittedDraftSerialized = serializeReminderDraft(form);
      if (submittedDraftSerialized && !env.user_draft) {
        env.user_draft = submittedDraftSerialized;
      }
      pendingReminderDraft = submittedDraftSerialized || null;
    }
    invokeHost(env).then(function(res) {
      if (isReminderAdd && pendingReminderDraft === submittedDraftSerialized) {
        pendingReminderDraft = null;
      }
      if (res && res.ok === true && isReminderAdd) {
        var targetForm = document.querySelector('form[data-doro-form="reminder.add"]') || form;
        var clearMatchingDraftInputs = function(f) {
          if (!f || !submittedDraftSnap) return;
          var nodes = f.querySelectorAll("[data-doro-draft]");
          for (var di = 0; di < nodes.length; di++) {
            var dKey = nodes[di].getAttribute("name") || ("idx:" + di);
            if ("value" in nodes[di] && Object.prototype.hasOwnProperty.call(submittedDraftSnap, dKey) && String(nodes[di].value || "") === submittedDraftSnap[dKey]) {
              nodes[di].value = "";
            }
          }
        };
        clearMatchingDraftInputs(targetForm);
        if (form !== targetForm) clearMatchingDraftInputs(form);
        var remainingDraft = serializeReminderDraft(targetForm);
        if (boot) boot.local_draft = remainingDraft;
        invokeHost({ kind: "local_draft", user_draft: remainingDraft, scroll_y: window.scrollY || 0 });
      }
    });
  });

  function activateTab(tab) {
    var list = tab.closest('[role="tablist"]');
    if (list) {
      var tabs = list.querySelectorAll('[role="tab"]');
      for (var i = 0; i < tabs.length; i++) {
        var active = tabs[i] === tab;
        tabs[i].setAttribute("aria-selected", active ? "true" : "false");
        tabs[i].setAttribute("tabindex", active ? "0" : "-1");
      }
      syncTabListPanels(list);
    }
    var ctrlID = tab.getAttribute("aria-controls") || "";
    var secName = tab.getAttribute("data-doro-tab-target") || "";
    var targetEl = (ctrlID && document.getElementById(ctrlID)) || (secName ? document.querySelector('[data-section="' + secName + '"]') : null);
    if (targetEl) {
      targetEl.hidden = false;
    }
    try { window.scrollTo(0, 0); } catch (e) {}
  }

  document.addEventListener("keydown", function(ev) {
    var tab = ev.target && ev.target.closest ? ev.target.closest('[role="tab"][data-doro-tab-target]') : null;
    if (!tab) return;
    var list = tab.closest('[role="tablist"]');
    if (!list) return;
    var tabs = Array.prototype.slice.call(list.querySelectorAll('[role="tab"]'));
    var idx = tabs.indexOf(tab);
    if (idx < 0 || tabs.length === 0) return;
    var nextIdx = -1;
    if (ev.key === "ArrowRight") nextIdx = (idx + 1) %% tabs.length;
    else if (ev.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) %% tabs.length;
    else if (ev.key === "Home") nextIdx = 0;
    else if (ev.key === "End") nextIdx = tabs.length - 1;
    if (nextIdx >= 0) {
      ev.preventDefault();
      tabs[nextIdx].focus();
      activateTab(tabs[nextIdx]);
    }
  });

  document.addEventListener("input", function(ev) {
    var el = ev.target;
    if (!el || !el.hasAttribute || !el.hasAttribute("data-doro-draft")) return;
    var draft = String(el.value || "");
    if (el.form && el.form.getAttribute("data-doro-form") === "reminder.add") {
      draft = serializeReminderDraft(el.form);
    }
    if (boot) boot.local_draft = draft;
    invokeHost({ kind: "local_draft", user_draft: draft, scroll_y: window.scrollY || 0 });
  });
})();
</script>
</body>
</html>`,
		html.EscapeString(title),
		themeVars,
		buildSystemAppBaseStyles(),
		html.EscapeString(appID),
		themeAttr,
		rootContent,
		bootJSON,
	)
}

func renderSystemSettingsBody(b *strings.Builder, proj SystemAppProjection) {
	ver := int64(1)
	theme := proj.Base.Theme
	fontSize := proj.Base.FontSize
	if fontSize <= 0 {
		fontSize = model.DefaultFontSize
	}
	fontFamily := proj.Base.FontFamily
	address := model.DefaultAddress
	savedHarness := string(proj.Base.HarnessKind)
	savedModel := proj.Base.Model
	savedEffort := ""
	actualHarness := ""
	actualModel := ""
	actualStatus := ""
	pendingTiming := ""
	waitingReason := ""
	needsRotation := false
	var secrets []model.SecretStatusView

	if proj.ConfigView != nil {
		if proj.ConfigView.Version > 0 {
			ver = proj.ConfigView.Version
		}
		if proj.ConfigView.Theme != "" {
			theme = proj.ConfigView.Theme
		}
		if proj.ConfigView.FontSize > 0 {
			fontSize = proj.ConfigView.FontSize
		}
		if proj.ConfigView.FontFamily != "" {
			fontFamily = proj.ConfigView.FontFamily
		}
		if proj.ConfigView.Address != "" {
			address = proj.ConfigView.Address
		}
		if proj.ConfigView.Saved != nil {
			savedHarness = string(proj.ConfigView.Saved.Harness)
			savedModel = proj.ConfigView.Saved.Model
			savedEffort = proj.ConfigView.Saved.Effort
		}
		if proj.ConfigView.Actual != nil {
			actualHarness = string(proj.ConfigView.Actual.Harness)
			actualModel = proj.ConfigView.Actual.Model
			actualStatus = proj.ConfigView.Actual.VerificationStatus
		}
		if proj.ConfigView.Pending != nil {
			pendingTiming = proj.ConfigView.Pending.EffectiveTiming
		}
		waitingReason = proj.ConfigView.WaitingReason
		needsRotation = proj.ConfigView.NeedsRotation
		secrets = proj.ConfigView.SecretsConfigured
	}

	offline := isSystemOfflineModelFree(proj)
	syncBadge := `<span class="badge-trust-system" data-core-reachable="true">配置已同步 · 权限实时生效</span>`
	if proj.Base.CoreOffline {
		syncBadge = `<span class="badge-danger" data-core-reachable="false">Core 连接已断开 · 离线只读诊断</span>`
	} else if offline {
		syncBadge = `<span class="badge-trust-system" data-core-reachable="true">Core 生命循环正常运行</span>`
	}

	fmt.Fprintf(b, `<div class="page-header">
  <div>
    <div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span><span>本地配置</span></div>
    <h1 class="page-title">设置</h1>
    <p class="page-sub">管理模型底座、外观字体、凭据与历史配置，改动实时同步，无需调用模型</p>
  </div>
  <div class="inline-group">%s</div>
</div>`, syncBadge)

	b.WriteString(`<div class="seg-tabs" role="tablist" aria-label="设置分类">
  <button id="tab-settings-models" type="button" role="tab" class="seg-tab" aria-selected="true" tabindex="0" aria-controls="panel-settings-models" data-doro-tab-target="effective-state">底座与模型</button>
  <button id="tab-settings-appearance" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-settings-appearance" data-doro-tab-target="settings-form">外观与字体</button>
  <button id="tab-settings-secrets" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-settings-secrets" data-doro-tab-target="secrets">受保护凭据</button>
  <button id="tab-settings-history" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-settings-history" data-doro-tab-target="history">Core 与诊断</button>
</div>`)

	// Screen 08: Warm-amber resilient offline Life Loop recovery section when model-free/waiting.
	renderOfflineRecoverySection(b, proj, ver, savedHarness, waitingReason)

	if waitingReason != "" {
		fmt.Fprintf(b, `<div class="warn" data-section="waiting-reason"><strong>等待修复：</strong>%s</div>`, html.EscapeString(waitingReason))
	}

	for _, c := range proj.Conflicts {
		if c.AppID == SystemAppSettingsID {
			fmt.Fprintf(b, `<div class="warn"><strong>版本冲突（草稿已保留）：</strong>期望 v%d，当前 v%d · 草稿：%s</div>`,
				c.ExpectedVersion, c.CurrentVersion, html.EscapeString(c.UserDraft))
		}
	}

	// Screen 07: Effective-value vs Requested-value live comparison banner.
	differs := (savedHarness != "" && actualHarness != "" && !strings.EqualFold(savedHarness, actualHarness)) ||
		(savedModel != "" && actualModel != "" && savedModel != actualModel) ||
		pendingTiming != "" || needsRotation
	diffBanner := `<span class="badge-trust-system">当前主线生效中 · 请求值与实际值一致</span>`
	if differs {
		timingNote := pendingTiming
		if timingNote == "" {
			timingNote = "下一主线段切换生效"
		}
		diffBanner = fmt.Sprintf(`<span class="badge-amber">请求值与实际生效值存在差异 · 生效时机：%s</span>`, html.EscapeString(timingNote))
	} else if actualHarness == "" && actualModel == "" {
		diffBanner = `<span class="badge-muted">待运行态验证</span>`
	}

	savedModelDisplay := formatFriendlyModelID(savedModel)
	actualModelDisplay := formatFriendlyModelID(actualModel)

	b.WriteString(`<div id="panel-settings-models" role="tabpanel" aria-labelledby="tab-settings-models" data-tab-panel="true">`)
	fmt.Fprintf(b, `<section class="card" data-section="effective-state">
  <div class="row">
    <div class="inline-group"><strong>主线默认执行（请求值 vs 实际生效值）</strong><span class="badge-primary">v%d</span></div>
    %s
  </div>
  <div class="row"><span>外观</span><span>%s · %dpx · %s</span></div>
  <div class="row"><span>已保存底座 / 模型（请求值）</span><code title="%s">%s / %s</code></div>
  <div class="row"><span>实际生效底座 / 模型</span><code title="%s">%s / %s (%s)</code></div>`,
		ver,
		diffBanner,
		html.EscapeString(theme), fontSize, html.EscapeString(chatFontLabel(fontFamily)),
		html.EscapeString(savedModel), html.EscapeString(savedHarness), html.EscapeString(savedModelDisplay),
		html.EscapeString(actualModel), html.EscapeString(actualHarness), html.EscapeString(actualModelDisplay), html.EscapeString(actualStatus),
	)
	if pendingTiming != "" {
		fmt.Fprintf(b, `<div class="row"><span>生效时机</span><span class="badge-muted">%s</span></div>`, html.EscapeString(pendingTiming))
	}
	if proj.LastChange != nil {
		fmt.Fprintf(b, `<div class="row"><span>最近变更</span><span class="subtle">v%d · 来源 %s · %s</span></div>`,
			proj.LastChange.Version, html.EscapeString(proj.LastChange.Source), html.EscapeString(proj.LastChange.Effective))
	}
	b.WriteString(`<p class="subtle" style="margin:6px 0 0 0">提示：主线不自动路由，由主人手动指定；更换底座将趁热生成交接块并开启新主线段，不丢失历史。</p></section>`)

	// Screen 07: Per-harness dual-toggle model policy matrix (accessible role="switch").
	renderHarnessModelPolicySection(b, proj.Harnesses, ver, savedHarness, actualHarness, savedModel)
	b.WriteString(`</div>`)

	// Tab 2: Appearance, font, and interactive settings form -> ActionConfigSet.
	lightBtnClass := ""
	darkBtnClass := ""
	sysBtnClass := ""
	switch strings.ToLower(strings.TrimSpace(theme)) {
	case "light":
		lightBtnClass = "primary"
	case "dark":
		darkBtnClass = "primary"
	default:
		sysBtnClass = "primary"
	}
	b.WriteString(`<div id="panel-settings-appearance" role="tabpanel" aria-labelledby="tab-settings-appearance" data-tab-panel="true" hidden>`)
	fmt.Fprintf(b, `<section class="card" data-section="appearance-preview">
  <div class="row">
    <div class="inline-group">
      <strong>外观快速预览</strong>
      <button type="button" class="%s" data-doro-action="config.set" data-doro-expected-version="%d" data-doro-params='{"theme":"light"}'>玫瑰与信笺（浅色）</button>
      <button type="button" class="%s" data-doro-action="config.set" data-doro-expected-version="%d" data-doro-params='{"theme":"dark"}'>夜樱与梅紫（暗色）</button>
      <button type="button" class="%s" data-doro-action="config.set" data-doro-expected-version="%d" data-doro-params='{"theme":"system"}'>跟随系统</button>
    </div>
    <span class="subtle">正文字号 %dpx · 字体 %s</span>
  </div>
</section>`,
		lightBtnClass, ver,
		darkBtnClass, ver,
		sysBtnClass, ver,
		fontSize, html.EscapeString(chatFontLabel(fontFamily)),
	)

	fmt.Fprintf(b, `<h2>交互设置与模型切换</h2>
<form class="card" data-doro-form="config.set" data-section="settings-form">
  <input type="hidden" name="_expected_version" value="%d">
  <div class="row"><label for="doro-set-theme">主题</label><select id="doro-set-theme" name="theme">
    <option value="system"%s>跟随系统</option>
    <option value="light"%s>浅色（玫瑰与信笺）</option>
    <option value="dark"%s>深色（夜樱与梅紫）</option>
  </select></div>
  <div class="row"><label for="doro-set-fontsize">字号（%d-%d）</label><input id="doro-set-fontsize" type="number" name="font_size" min="%d" max="%d" value="%d"></div>
  <div class="row"><label for="doro-set-address">称呼</label><input id="doro-set-address" type="text" name="address" value="%s" data-doro-draft="true" data-doro-allow-empty="1"></div>
  <div class="row"><label for="doro-set-harness">主线底座</label><input id="doro-set-harness" type="text" name="harness" value="%s"></div>
  <div class="row"><label for="doro-set-model">主线模型</label><input id="doro-set-model" type="text" name="model" value="%s" title="%s"></div>
  <div class="row"><label for="doro-set-effort">思考强度</label><input id="doro-set-effort" type="text" name="effort" value="%s" data-doro-allow-empty="1"></div>
  <div class="actions"><button type="submit" class="primary">保存设置</button></div>
</form></div>`,
		ver,
		selectedAttr(theme == "system"), selectedAttr(theme == "light"), selectedAttr(theme == "dark"),
		model.MinFontSize, model.MaxFontSize, model.MinFontSize, model.MaxFontSize, fontSize,
		html.EscapeString(address),
		html.EscapeString(savedHarness),
		html.EscapeString(savedModel),
		html.EscapeString(savedModel),
		html.EscapeString(savedEffort),
	)

	// Tab 3: Protected secrets.
	b.WriteString(`<div id="panel-settings-secrets" role="tabpanel" aria-labelledby="tab-settings-secrets" data-tab-panel="true" hidden><h2>受保护凭据输入</h2><div class="card" data-section="secrets">`)
	if len(secrets) == 0 {
		b.WriteString(`<div class="muted">尚未配置凭据环境变量（仅通过受保护输入写入，永不进入事件、对话或历史）。</div>`)
	} else {
		for _, sec := range secrets {
			status := "未配置"
			if sec.Configured {
				status = "已配置 " + model.RedactedSecretValue
			}
			fmt.Fprintf(b, `<div class="row"><code>%s</code><span class="badge-muted">%s</span></div>`,
				html.EscapeString(sec.Key), html.EscapeString(status))
		}
	}
	b.WriteString(`<form data-doro-form="protected_secret" data-doro-kind="protected_secret" style="margin-top:8px">
  <div class="row"><input type="text" name="secret_key" placeholder="环境变量名（如 OPENAI_API_KEY）"><input type="password" name="secret_value" autocomplete="off" placeholder="受保护凭据值"><button type="submit">写入凭据</button></div>
</form></div></div>`)

	// Tab 4: Core history, rollback, and configuration schema diagnostics.
	b.WriteString(`<div id="panel-settings-history" role="tabpanel" aria-labelledby="tab-settings-history" data-tab-panel="true" hidden><h2>配置历史与回退</h2><div class="card" data-section="history">`)
	if len(proj.ConfigHistory) == 0 {
		b.WriteString(`<div class="muted">暂无配置历史记录。</div>`)
	} else {
		start := len(proj.ConfigHistory) - 5
		if start < 0 {
			start = 0
		}
		for i := len(proj.ConfigHistory) - 1; i >= start; i-- {
			rev := proj.ConfigHistory[i]
			rbParams := fmt.Sprintf(`{"target_version":%d}`, rev.Version)
			fmt.Fprintf(b, `<div class="row"><span><strong>v%d</strong> · %s (%s)</span><span class="actions" style="margin:0"><span class="badge-muted">%s</span><button type="button" data-doro-action="config.rollback" data-doro-params='%s'>回退到此版本</button></span></div>`,
				rev.Version, html.EscapeString(rev.Source), html.EscapeString(rev.Reason), html.EscapeString(rev.Effective), html.EscapeString(rbParams))
		}
	}
	b.WriteString(`</div>`)

	fields := proj.ConfigFields
	if len(fields) == 0 {
		fields = model.BuiltinConfigFieldSpecs()
	}
	b.WriteString(`<h2>配置项说明</h2><div class="card" data-section="schema">`)
	for _, f := range fields {
		timing := f.EffectiveTiming
		if timing == "" {
			timing = "immediate"
		}
		sensTag := ""
		if f.Sensitive {
			sensTag = ` <span class="badge-muted">受保护输入 · 不可回读</span>`
		}
		fmt.Fprintf(b, `<div class="row"><span><code>%s</code> · %s%s</span><span class="badge-muted">%s</span></div>`,
			html.EscapeString(f.Key), html.EscapeString(f.Label), sensTag, html.EscapeString(timing))
	}
	b.WriteString(`</div></div>`)
}

func selectedAttr(cond bool) string {
	if cond {
		return " selected"
	}
	return ""
}

func renderSystemMemoryBody(b *strings.Builder, proj SystemAppProjection) {
	var activeAgreements []model.Agreement
	for _, ag := range proj.Agreements {
		if ag.Active {
			activeAgreements = append(activeAgreements, ag)
		}
	}
	var activeCognitions []model.Cognition
	for _, cg := range proj.Cognitions {
		if cg.Active {
			activeCognitions = append(activeCognitions, cg)
		}
	}

	b.WriteString(`<div class="page-header">
  <div>
    <div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span><span>本地记忆库</span></div>
    <h1 class="page-title">记忆与约定</h1>
    <p class="page-sub">管理长期约定、当前认知与对话归档；所有约定均可核对原话，修订在下一轮生效</p>
  </div>
  <div class="inline-group">
    <button type="button" data-doro-action="dream.trigger">触发做梦整理</button>
  </div>
</div>`)

	fmt.Fprintf(b, `<div class="seg-tabs" role="tablist" aria-label="记忆与约定视图切换">
  <button id="tab-memory-agreements" type="button" role="tab" class="seg-tab" aria-selected="true" tabindex="0" aria-controls="panel-memory-agreements" data-doro-tab-target="agreements">长期约定 (%d)</button>
  <button id="tab-memory-cognitions" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-memory-cognitions" data-doro-tab-target="cognitions">当前认知 (%d)</button>
  <button id="tab-memory-spine" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-memory-spine" data-doro-tab-target="summary-spine">按段历史 (%d)</button>
</div>`, len(activeAgreements), len(activeCognitions), len(proj.Segments))

	for _, c := range proj.Conflicts {
		if c.AppID == SystemAppMemoryID {
			fmt.Fprintf(b, `<div class="warn"><strong>认知版本冲突（草稿已保留）：</strong>对象 %s 期望 v%d，当前 v%d · 草稿：%s</div>`,
				html.EscapeString(c.ObjectID), c.ExpectedVersion, c.CurrentVersion, html.EscapeString(c.UserDraft))
		}
	}

	fmt.Fprintf(b, `<div id="panel-memory-agreements" role="tabpanel" aria-labelledby="tab-memory-agreements" data-section="agreements" data-tab-panel="true"><h2>长期约定（%d）</h2>`, len(activeAgreements))
	if len(activeAgreements) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期约定。</div></div>`)
	} else {
		for _, ag := range activeAgreements {
			hasSrc := strings.TrimSpace(ag.SourceMsgID) != ""
			badge := `<span class="badge-muted">待核验出处</span>`
			if hasSrc {
				badge = `<span class="badge-trust-system">master 原话核验</span>`
			}
			fmt.Fprintf(b, `<article class="card" data-agreement-id="%s">
  <div class="row">
    <div class="inline-group"><code>%s</code><strong>%s</strong></div>
    <div class="inline-group">%s<span class="badge-trust-system">生效中</span></div>
  </div>
  <div class="quote">原话（<code>%s</code>）：“%s”</div>
  <div class="actions">`,
				html.EscapeString(ag.ID),
				html.EscapeString(ag.ID),
				html.EscapeString(ag.Text),
				badge,
				html.EscapeString(ag.SourceMsgID),
				html.EscapeString(ag.SourceQuote),
			)
			if hasSrc {
				fmt.Fprintf(b, `<button type="button" data-doro-kind="verify_agreement" data-doro-action="history.get" data-doro-target="%s" data-doro-source-msg="%s">核对本地原话</button>`,
					html.EscapeString(ag.ID), html.EscapeString(ag.SourceMsgID))
			}
			fmt.Fprintf(b, `<button type="button" data-doro-action="agreement.remove" data-doro-target="%s">撤回约定</button></div></article>`,
				html.EscapeString(ag.ID))
		}
	}
	b.WriteString(`</div>`)

	fmt.Fprintf(b, `<div id="panel-memory-cognitions" role="tabpanel" aria-labelledby="tab-memory-cognitions" data-section="cognitions" data-tab-panel="true" hidden><h2>长期认知（%d · 存储版本 v%d）</h2>`, len(activeCognitions), proj.Dream.CognitionStoreVersion)
	if len(activeCognitions) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期认知。</div></div>`)
	} else {
		for _, cg := range activeCognitions {
			pinTag := ""
			if cg.Pinned {
				pinTag = ` <span class="badge-primary">已置顶</span>`
			}
			fmt.Fprintf(b, `<article class="card" data-cognition-id="%s" data-version="%d">
  <div class="row"><div>%s</div><div class="inline-group"><span class="badge-muted">v%d</span>%s</div></div>`,
				html.EscapeString(cg.ID), cg.Version, html.EscapeString(cg.Text), cg.Version, pinTag)
			if len(cg.History) > 0 {
				last := cg.History[len(cg.History)-1]
				fmt.Fprintf(b, `<div class="subtle">最近修订：v%d · 来源 %s · %s</div>`,
					last.Version, html.EscapeString(last.Source), html.EscapeString(last.Reason))
			}
			fmt.Fprintf(b, `<form data-doro-form="cognition.update" data-doro-target="%s" style="margin-top:8px">
    <input type="hidden" name="_expected_version" value="%d">
    <div class="row"><input type="text" name="text" value="%s" data-doro-draft="true" style="flex:1"><button type="submit">保存修订</button><button type="button" data-doro-action="cognition.remove" data-doro-target="%s">删除</button></div>
  </form></article>`,
				html.EscapeString(cg.ID), cg.Version, html.EscapeString(cg.Text), html.EscapeString(cg.ID))
		}
	}
	b.WriteString(`</div>`)

	// Screen 05: Summary Spine (zero-inference sliding window) + read-only sealed segment handoffs.
	b.WriteString(`<div id="panel-memory-spine" role="tabpanel" aria-labelledby="tab-memory-spine" data-tab-panel="true" hidden>`)
	renderMemorySummarySpine(b, proj.Segments, proj.Dream)

	if len(proj.Segments) > 0 {
		fmt.Fprintf(b, `<div data-section="segments" data-readonly="true"><h2>按段历史与封存交接（%d）</h2>`, len(proj.Segments))
		for _, seg := range proj.Segments {
			fmt.Fprintf(b, `<div class="card" data-segment-id="%s" data-readonly="true">
  <div class="row"><code>%s</code><span class="badge-muted">%s · %s</span></div>`,
				html.EscapeString(seg.SegmentID), html.EscapeString(seg.SegmentID), html.EscapeString(seg.Ref), html.EscapeString(string(seg.Status)))
			if seg.Handoff != nil && strings.TrimSpace(seg.Handoff.Summary) != "" {
				fmt.Fprintf(b, `<div class="muted">交接（%s）：%s</div>`,
					html.EscapeString(seg.Handoff.Source), html.EscapeString(seg.Handoff.Summary))
			}
			b.WriteString(`</div>`)
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
}

func formatReminderLocalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(time.Local).Format("2006-01-02 15:04")
}

func reminderStatusLabel(status model.ReminderStatus) string {
	switch status {
	case model.ReminderActive:
		return "运行中"
	case model.ReminderPaused:
		return "已暂停"
	case model.ReminderFired:
		return "已触发"
	case model.ReminderSatisfied:
		return "已收到回复"
	case model.ReminderCancelled:
		return "已取消"
	default:
		return string(status)
	}
}

func renderSystemScheduleBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<div class="page-header">
  <div>
    <div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span><span>定时提醒与自动化</span></div>
    <h1 class="page-title">反射规则与提醒</h1>
    <p class="page-sub">定时提醒与自动规则由本地后台独立执行，断网或无模型时也能准时运行</p>
  </div>
</div>`)

	fmt.Fprintf(b, `<div class="seg-tabs" role="tablist" aria-label="反射规则分类切换">
  <button id="tab-schedule-reminders" type="button" role="tab" class="seg-tab" aria-selected="true" tabindex="0" aria-controls="panel-schedule-reminders" data-doro-tab-target="reminders">定时提醒 (%d)</button>
  <button id="tab-schedule-reflex" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-schedule-reflex" data-doro-tab-target="reflex-rules">持久反射 (%d)</button>
  <button id="tab-schedule-candidates" type="button" role="tab" class="seg-tab" aria-selected="false" tabindex="-1" aria-controls="panel-schedule-candidates" data-doro-tab-target="dream-candidates">做梦候选 · 待审批 (%d)</button>
</div>`, len(proj.Reminders), len(proj.ReflexRules), len(proj.Candidates))

	fmt.Fprintf(b, `<div id="panel-schedule-reminders" role="tabpanel" aria-labelledby="tab-schedule-reminders" data-section="reminders" data-tab-panel="true">
<form class="card" data-doro-form="reminder.add" data-section="reminder-add">
  <div class="row"><input type="text" name="text" placeholder="新提醒内容" data-doro-draft="true" style="flex:1"><input type="text" name="when" value="+30m" style="width:110px"><button type="submit" class="primary">添加提醒</button></div>
  <label>此前收到这句回复就不提醒<input type="text" name="unless_reply" data-doro-draft="true" placeholder="可选，整句匹配"></label>
</form>
<h2>提醒（%d）</h2>`, len(proj.Reminders))
	if len(proj.Reminders) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无提醒。</div></div>`)
	} else {
		for _, rem := range proj.Reminders {
			fireAtLocal := formatReminderLocalTime(rem.FireAt)
			var schedHTML strings.Builder
			if strings.TrimSpace(rem.CronExpr) != "" {
				schedHTML.WriteString(html.EscapeString(rem.CronExpr))
				if tz := strings.TrimSpace(rem.Timezone); tz != "" {
					fmt.Fprintf(&schedHTML, ` <span class="badge-muted">%s</span>`, html.EscapeString(tz))
				}
				if fireAtLocal != "" {
					isoUTC := rem.FireAt.UTC().Format(time.RFC3339)
					fmt.Fprintf(&schedHTML, ` · 下次 <time datetime="%s" data-doro-local-time="%s">%s</time>`,
						html.EscapeString(isoUTC), html.EscapeString(isoUTC), html.EscapeString(fireAtLocal))
				}
			} else if fireAtLocal != "" {
				isoUTC := rem.FireAt.UTC().Format(time.RFC3339)
				fmt.Fprintf(&schedHTML, `<time datetime="%s" data-doro-local-time="%s">%s</time>`,
					html.EscapeString(isoUTC), html.EscapeString(isoUTC), html.EscapeString(fireAtLocal))
			}
			if rem.UnlessReply != "" {
				if schedHTML.Len() > 0 {
					schedHTML.WriteString(" · ")
				}
				schedHTML.WriteString(html.EscapeString("约定回复「" + rem.UnlessReply + "」"))
			}

			statusText := reminderStatusLabel(rem.Status)
			statusBadge := `<span class="badge-muted">` + html.EscapeString(statusText) + `</span>`
			if rem.Status == model.ReminderActive {
				statusBadge = `<span class="badge-trust-system">免模型执行 · ` + html.EscapeString(statusText) + `</span>`
			}
			fmt.Fprintf(b, `<article class="card" data-reminder-id="%s">
  <div class="row">
    <div class="inline-group"><strong>%s</strong>%s</div>
    <div class="inline-group">`,
				html.EscapeString(rem.ID), html.EscapeString(rem.Text), statusBadge)
			if rem.Status == model.ReminderActive || rem.Status == model.ReminderPaused {
				stateLbl := "已暂停"
				if rem.Status == model.ReminderActive {
					stateLbl = "已启用"
				}
				fmt.Fprintf(b, `<div class="switch-pair"><span class="switch-label" data-doro-switch-state-label="1">%s</span>`, stateLbl)
				renderAccessibleSwitchHTML(b, switchHTMLOptions{
					ID:              "sw-rem-" + sanitizeDOMID(rem.ID),
					Checked:         rem.Status == model.ReminderActive,
					AriaLabel:       fmt.Sprintf("启用提醒 %s：%s", rem.ID, rem.Text),
					SwitchAction:    "reminder.toggle",
					SwitchOnAction:  string(model.ActionReminderResume),
					SwitchOffAction: string(model.ActionReminderPause),
					TargetID:        rem.ID,
				})
				b.WriteString(`</div>`)
			}
			if rem.Status != model.ReminderCancelled {
				fmt.Fprintf(b, `<button type="button" data-doro-action="reminder.delete" data-doro-target="%s">取消</button>`, html.EscapeString(rem.ID))
			}
			fmt.Fprintf(b, `</div></div>
  <div class="subtle">%s</div>
</article>`, schedHTML.String())
		}
	}

	if len(proj.Triggers) > 0 {
		fmt.Fprintf(b, `<h2>最近提醒触发记录（%d）</h2><div class="card" data-section="triggers">`, len(proj.Triggers))
		for _, tr := range proj.Triggers {
			fmt.Fprintf(b, `<div class="row"><span><code>%s</code> · %s</span><button type="button" data-doro-action="reminder.ack" data-doro-target="%s">确认已读</button></div>`,
				html.EscapeString(tr.ID), html.EscapeString(string(tr.Status)), html.EscapeString(tr.ID))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)

	fmt.Fprintf(b, `<div id="panel-schedule-reflex" role="tabpanel" aria-labelledby="tab-schedule-reflex" data-section="reflex-rules" data-tab-panel="true" hidden><h2>持久反射规则（%d）</h2>`, len(proj.ReflexRules))
	if len(proj.ReflexRules) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无持久反射规则。</div></div>`)
	} else {
		for _, rule := range proj.ReflexRules {
			isEnabled := rule.Status == model.ReflexRuleEnabled
			modeBadge := `<span class="badge-muted">已由主人暂停</span>`
			if isEnabled {
				modeBadge = `<span class="badge-trust-system">免模型执行</span>`
			} else if rule.Status != model.ReflexRulePaused {
				modeBadge = fmt.Sprintf(`<span class="badge-muted">%s</span>`, html.EscapeString(string(rule.Status)))
			}
			tzBadge := ""
			if strings.TrimSpace(rule.Trigger.Timezone) != "" {
				tzBadge = fmt.Sprintf(`<span class="badge-muted">%s</span>`, html.EscapeString(rule.Trigger.Timezone))
			}
			scopeDesc := "本地通知"
			if len(rule.Scope.AllowedActions) > 0 {
				parts := make([]string, 0, len(rule.Scope.AllowedActions))
				for _, a := range rule.Scope.AllowedActions {
					parts = append(parts, string(a))
				}
				scopeDesc = strings.Join(parts, " · ") + " · 本地通知"
			}
			fmt.Fprintf(b, `<article class="card" data-reflex-id="%s" data-version="%d">
  <div class="row">
    <div class="inline-group">
      <code>%s</code>
      <strong>%s</strong>
      %s
      %s
      <span class="badge-primary">v%d · %s</span>
    </div>`,
				html.EscapeString(rule.ID), rule.Version,
				html.EscapeString(rule.ID),
				html.EscapeString(rule.Name),
				modeBadge,
				tzBadge,
				rule.Version, html.EscapeString(string(rule.Status)),
			)
			isTerminal := rule.Status == model.ReflexRuleRevoked || rule.Status == model.ReflexRuleSuperseded
			switchOnAct := string(model.ActionReflexResume)
			if rule.Status == model.ReflexRuleDraft {
				switchOnAct = string(model.ActionReflexEnable)
			}
			renderAccessibleSwitchHTML(b, switchHTMLOptions{
				ID:              "sw-reflex-" + sanitizeDOMID(rule.ID),
				Checked:         isEnabled,
				Disabled:        isTerminal,
				AriaLabel:       fmt.Sprintf("启用 %s：%s", rule.ID, rule.Name),
				SwitchAction:    "reflex.toggle",
				SwitchOnAction:  switchOnAct,
				SwitchOffAction: string(model.ActionReflexPause),
				TargetID:        rule.ID,
			})
			fmt.Fprintf(b, `</div>
  <div class="muted">授权：%s</div>
  <div class="subtle">触发：%s · 命中次数：%d</div>`,
				html.EscapeString(scopeDesc),
				html.EscapeString(string(rule.Trigger.Kind)), rule.FireCount)
			if rule.BlockedReason != "" {
				fmt.Fprintf(b, `<div class="warn" style="margin-top:8px">阻塞原因：%s</div>`, html.EscapeString(rule.BlockedReason))
			}
			b.WriteString(`<div class="actions">`)
			if isTerminal {
				fmt.Fprintf(b, `<button type="button" disabled aria-disabled="true" data-doro-action="reflex.test_run" data-doro-target="%s">试跑</button>
    <button type="button" disabled aria-disabled="true" data-doro-action="reflex.pause" data-doro-target="%s">暂停</button>
    <button type="button" disabled aria-disabled="true" data-doro-action="reflex.resume" data-doro-target="%s">恢复</button>
    <button type="button" disabled aria-disabled="true" data-doro-action="reflex.revoke" data-doro-target="%s">撤销</button>
    <span class="subtle" data-rule-terminal="true">规则已永久终止（%s），不可再执行操作</span>`,
					html.EscapeString(rule.ID), html.EscapeString(rule.ID), html.EscapeString(rule.ID), html.EscapeString(rule.ID), html.EscapeString(string(rule.Status)))
			} else {
				pauseDisabled := ""
				if rule.Status != model.ReflexRuleEnabled {
					pauseDisabled = ` disabled aria-disabled="true"`
				}
				resumeDisabled := ""
				if rule.Status != model.ReflexRulePaused {
					resumeDisabled = ` disabled aria-disabled="true"`
				}
				fmt.Fprintf(b, `<button type="button" data-doro-action="reflex.test_run" data-doro-target="%s">试跑</button>
    <button type="button"%s data-doro-action="reflex.pause" data-doro-target="%s">暂停</button>
    <button type="button"%s data-doro-action="reflex.resume" data-doro-target="%s">恢复</button>
    <button type="button" data-doro-action="reflex.revoke" data-doro-target="%s">撤销</button>`,
					html.EscapeString(rule.ID),
					pauseDisabled, html.EscapeString(rule.ID),
					resumeDisabled, html.EscapeString(rule.ID),
					html.EscapeString(rule.ID))
			}
			b.WriteString(`</div></article>`)
		}
	}

	if len(proj.ReflexRuns) > 0 {
		fmt.Fprintf(b, `<h2>反射执行记录（%d）</h2><div class="card" data-section="reflex-runs">`, len(proj.ReflexRuns))
		for _, run := range proj.ReflexRuns {
			fmt.Fprintf(b, `<div class="row"><code>%s</code><span class="badge-muted">%s · %s</span></div>`,
				html.EscapeString(run.RuleID), html.EscapeString(string(run.Status)), html.EscapeString(run.Reason))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)

	// Screen 06: Dream pending-approval ZERO-permission candidate cards.
	renderDreamCandidatesSection(b, proj.Candidates)
}

func renderSystemBoardBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<div class="page-header">
  <div>
    <div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span><span>受管任务看板</span></div>
    <h1 class="page-title">任务看板</h1>
    <p class="page-sub">任务状态由 Core 权威持有 · 取消操作立即走控制路径，不等待模型回复</p>
  </div>
</div>`)

	if len(proj.Tasks) == 0 && len(proj.Base.Tasks) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无受管任务。</div></div>`)
		return
	}
	if len(proj.Tasks) > 0 {
		for _, t := range proj.Tasks {
			fmt.Fprintf(b, `<article class="card" data-task-id="%s" data-version="%d">
  <div class="row"><strong>%s</strong><span class="badge-primary">%s</span></div>
  <div class="subtle">ID: <code>%s</code> · v%d · 来源: %s</div>
  <div class="actions"><button type="button" data-doro-action="task.cancel" data-doro-target="%s">立即取消任务</button></div>
</article>`,
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.Title), html.EscapeString(t.Status),
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.UpdatedBy), html.EscapeString(t.ID))
		}
		return
	}
	for _, t := range proj.Base.Tasks {
		fmt.Fprintf(b, `<article class="card" data-task-id="%s">
  <div class="row"><strong>%s</strong><span class="badge-primary">%s</span></div>
  <div class="subtle">ID: <code>%s</code></div>
  <div class="actions"><button type="button" data-doro-action="task.cancel" data-doro-target="%s">立即取消任务</button></div>
</article>`,
			html.EscapeString(t.ID), html.EscapeString(t.Title), html.EscapeString(t.Status), html.EscapeString(t.ID), html.EscapeString(t.ID))
	}
}
