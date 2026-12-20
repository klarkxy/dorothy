package ui

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"

	"dorothy/internal/model"
)

// RenderSystemAppHTML renders a completely offline, zero-network-dependency
// interactive local HTML document for one of Dorothy's built-in system WebView
// Apps (Settings, Memory, Schedule, or Board).
//
// Security & isolation invariants:
//   - Offline CSP: default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:;
//   - Interactive forms/buttons dispatch strictly through window.mygo.call("dorothySystem.Dispatch", ...)
//     with the view's host-bound SystemViewBootstrap (ViewID, NavEpoch, Origin, ChannelToken).
//   - Strictly omits IPC endpoints, bearer tokens, raw credentials, and internal ACP session IDs (V2-07, V2-43, V2-44).
func RenderSystemAppHTML(appID string, proj SystemAppProjection, dark bool) string {
	bg, fg, card, muted, accent, warnBg, warnFg, inputBg := "#FAF7F4", "#2B2127", "#FFFFFF", "#5D4E57", "#A83862", "#FDF2F4", "#9E2A4B", "#FAF7F4"
	if dark {
		bg, fg, card, muted, accent, warnBg, warnFg, inputBg = "#161317", "#F1E9ED", "#1F1A20", "#C2B3BC", "#E58AAA", "#2D1820", "#F3A3B8", "#161317"
	}

	spec, ok := LookupSystemAppSpec(appID)
	title := appID
	if ok {
		title = spec.Title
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
		fmt.Fprintf(&body, `<h1>%s</h1><p class="muted">内置系统 App 视图</p>`, html.EscapeString(title))
	}

	bootJSON := "null"
	if proj.ViewBootstrap != nil {
		if raw, err := json.Marshal(proj.ViewBootstrap); err == nil {
			// Escape "</" to prevent any accidental script-tag breakout.
			bootJSON = strings.ReplaceAll(string(raw), "</", `<\/`)
		}
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:;">
<title>Dorothy 系统 App - %s</title>
<style>
  * { box-sizing: border-box; }
  body { margin: 0; padding: 16px; background: %s; color: %s; font: 13.5px/1.55 system-ui, -apple-system, sans-serif; }
  h1 { font-size: 16px; margin: 0 0 6px 0; }
  h2 { font-size: 13px; margin: 14px 0 8px 0; color: %s; text-transform: none; }
  .muted { color: %s; font-size: 12px; margin: 0 0 10px 0; }
  .card { background: %s; border: 1px solid rgba(128,128,128,0.22); border-radius: 10px; padding: 12px; margin-bottom: 10px; }
  .row { display: flex; justify-content: space-between; align-items: center; gap: 8px; padding: 4px 0; flex-wrap: wrap; }
  .badge { display: inline-block; padding: 1px 7px; border-radius: 99px; background: %s; color: #fff; font-size: 11px; }
  .badge-muted { display: inline-block; padding: 1px 7px; border-radius: 99px; background: rgba(128,128,128,0.18); color: %s; font-size: 11px; }
  .warn { background: %s; color: %s; border: 1px solid rgba(158,42,75,0.28); border-radius: 10px; padding: 10px 12px; margin-bottom: 10px; font-size: 12px; }
  .status-banner { display: none; border-radius: 8px; padding: 8px 10px; margin-bottom: 10px; font-size: 12px; border: 1px solid rgba(128,128,128,0.28); background: %s; }
  .status-banner.visible { display: block; }
  code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11.5px; }
  .quote { border-left: 2px solid %s; padding-left: 8px; margin: 6px 0; color: %s; font-size: 12px; }
  input, select, textarea { background: %s; color: %s; border: 1px solid rgba(128,128,128,0.32); border-radius: 7px; padding: 5px 8px; font: inherit; font-size: 12.5px; }
  button { cursor: pointer; border-radius: 7px; border: 1px solid rgba(128,128,128,0.28); background: %s; color: %s; padding: 5px 10px; font-size: 12px; }
  button.primary { background: %s; color: #fff; border-color: transparent; }
  .actions { display: flex; gap: 6px; flex-wrap: wrap; margin-top: 8px; }
</style>
</head>
<body data-system-app="%s" data-offline="true">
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
  function restoreDraftAndScroll(b) {
    if (!b) return;
    if (b.local_draft) {
      var draftEl = document.querySelector("[data-doro-draft]");
      if (draftEl && "value" in draftEl) draftEl.value = b.local_draft;
    }
    if (typeof b.scroll_y === "number" && b.scroll_y > 0) {
      try { window.scrollTo(0, b.scroll_y); } catch (e) {}
    }
  }
  restoreDraftAndScroll(boot);

  // In-place live refresh hook called by SidebarManager.RefreshOpenSystemViews
  // so Core state updates never wipe active typing, focus, caret, or scroll.
  window.__dorothySystemApplyUpdate = function(nextBodyHTML, nextBoot) {
    var root = document.getElementById("doro-app-root");
    if (!root) return false;
    var savedScrollY = window.scrollY || 0;
    var activeEl = document.activeElement;
    var activeName = activeEl && activeEl.getAttribute ? activeEl.getAttribute("name") : "";
    var activeVal = activeEl && ("value" in activeEl) ? activeEl.value : null;
    var selStart = activeEl && typeof activeEl.selectionStart === "number" ? activeEl.selectionStart : null;
    var selEnd = activeEl && typeof activeEl.selectionEnd === "number" ? activeEl.selectionEnd : null;
    var draftValues = {};
    var draftNodes = root.querySelectorAll("[data-doro-draft]");
    for (var i = 0; i < draftNodes.length; i++) {
      var dn = draftNodes[i];
      var key = dn.getAttribute("name") || ("idx:" + i);
      if ("value" in dn) draftValues[key] = dn.value;
    }
    if (nextBoot) {
      boot = nextBoot;
      window.__dorothySystemView = boot;
    }
    root.innerHTML = nextBodyHTML;
    var newDraftNodes = root.querySelectorAll("[data-doro-draft]");
    for (var j = 0; j < newDraftNodes.length; j++) {
      var ndn = newDraftNodes[j];
      var nkey = ndn.getAttribute("name") || ("idx:" + j);
      if (Object.prototype.hasOwnProperty.call(draftValues, nkey) && "value" in ndn) {
        ndn.value = draftValues[nkey];
      }
    }
    if (activeName) {
      var restored = root.querySelector('[name="' + activeName.replace(/"/g, '\\"') + '"]');
      if (restored) {
        if (activeVal !== null && "value" in restored) restored.value = activeVal;
        if (typeof restored.focus === "function") restored.focus();
        if (selStart !== null && selEnd !== null && typeof restored.setSelectionRange === "function") {
          try { restored.setSelectionRange(selStart, selEnd); } catch (e) {}
        }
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
    var btn = ev.target && ev.target.closest ? ev.target.closest("[data-doro-action]") : null;
    if (!btn) return;
    ev.preventDefault();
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
    invokeHost(env);
  });

  document.addEventListener("input", function(ev) {
    var el = ev.target;
    if (!el || !el.hasAttribute || !el.hasAttribute("data-doro-draft")) return;
    invokeHost({ kind: "local_draft", user_draft: String(el.value || ""), scroll_y: window.scrollY || 0 });
  });
})();
</script>
</body>
</html>`,
		html.EscapeString(title),
		bg, fg, muted, muted, card, accent, fg, warnBg, warnFg, card, accent, muted, inputBg, fg, card, fg, accent,
		html.EscapeString(appID),
		body.String(),
		bootJSON,
	)
}

func renderSystemSettingsBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<h1>设置（系统 App）</h1>`)
	b.WriteString(`<p class="muted">共用自描述配置服务与业务事件 · 无需 App Context、外部 Bridge 或模型推理</p>`)

	ver := int64(1)
	theme := proj.Base.Theme
	fontSize := proj.Base.FontSize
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
		secrets = proj.ConfigView.SecretsConfigured
	}

	if waitingReason != "" {
		fmt.Fprintf(b, `<div class="warn"><strong>等待修复：</strong>%s</div>`, html.EscapeString(waitingReason))
	}

	for _, c := range proj.Conflicts {
		if c.AppID == SystemAppSettingsID {
			fmt.Fprintf(b, `<div class="warn"><strong>版本冲突（草稿已保留）：</strong>期望 v%d，当前 v%d · 草稿：%s</div>`,
				c.ExpectedVersion, c.CurrentVersion, html.EscapeString(c.UserDraft))
		}
	}

	fmt.Fprintf(b, `<div class="card" data-section="effective-state">
  <div class="row"><strong>配置版本</strong><span class="badge">v%d</span></div>
  <div class="row"><span>外观</span><span>%s · %dpx · %s</span></div>
  <div class="row"><span>已保存底座 / 模型</span><code>%s / %s</code></div>
  <div class="row"><span>实际生效底座 / 模型</span><code>%s / %s (%s)</code></div>`,
		ver,
		html.EscapeString(theme), fontSize, html.EscapeString(fontFamily),
		html.EscapeString(savedHarness), html.EscapeString(savedModel),
		html.EscapeString(actualHarness), html.EscapeString(actualModel), html.EscapeString(actualStatus),
	)
	if pendingTiming != "" {
		fmt.Fprintf(b, `<div class="row"><span>生效时机</span><span class="badge-muted">%s</span></div>`, html.EscapeString(pendingTiming))
	}
	if proj.LastChange != nil {
		fmt.Fprintf(b, `<div class="row"><span>最近变更</span><span class="muted">v%d · 来源 %s · %s</span></div>`,
			proj.LastChange.Version, html.EscapeString(proj.LastChange.Source), html.EscapeString(proj.LastChange.Effective))
	}
	b.WriteString(`</div>`)

	// Interactive settings form -> ActionConfigSet with expected_version.
	fmt.Fprintf(b, `<h2>交互设置与模型切换</h2>
<form class="card" data-doro-form="config.set" data-section="settings-form">
  <input type="hidden" name="_expected_version" value="%d">
  <div class="row"><label>主题</label><select name="theme">
    <option value="system"%s>跟随系统</option>
    <option value="light"%s>浅色</option>
    <option value="dark"%s>深色</option>
  </select></div>
  <div class="row"><label>字号（%d-%d）</label><input type="number" name="font_size" min="%d" max="%d" value="%d"></div>
  <div class="row"><label>称呼</label><input type="text" name="address" value="%s" data-doro-draft="true" data-doro-allow-empty="1"></div>
  <div class="row"><label>主线底座</label><input type="text" name="harness" value="%s"></div>
  <div class="row"><label>主线模型</label><input type="text" name="model" value="%s"></div>
  <div class="row"><label>思考强度</label><input type="text" name="effort" value="%s" data-doro-allow-empty="1"></div>
  <div class="actions"><button type="submit" class="primary">保存设置</button></div>
</form>`,
		ver,
		selectedAttr(theme == "system"), selectedAttr(theme == "light"), selectedAttr(theme == "dark"),
		model.MinFontSize, model.MaxFontSize, model.MinFontSize, model.MaxFontSize, fontSize,
		html.EscapeString(address),
		html.EscapeString(savedHarness),
		html.EscapeString(savedModel),
		html.EscapeString(savedEffort),
	)

	if len(proj.Harnesses) > 0 {
		b.WriteString(`<h2>可用底座与策略状态</h2><div class="card" data-section="harnesses">`)
		for _, h := range proj.Harnesses {
			fmt.Fprintf(b, `<div class="row"><span><strong>%s</strong> (<code>%s</code>)</span><span class="badge-muted">%s · %s</span></div>`,
				html.EscapeString(h.Name), html.EscapeString(h.ID), html.EscapeString(string(h.Availability)), html.EscapeString(string(h.Policy.Mode)))
		}
		b.WriteString(`</div>`)
	}

	fields := proj.ConfigFields
	if len(fields) == 0 {
		fields = model.BuiltinConfigFieldSpecs()
	}
	b.WriteString(`<h2>自描述配置项</h2><div class="card" data-section="schema">`)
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
	b.WriteString(`</div>`)

	b.WriteString(`<h2>受保护凭据输入</h2><div class="card" data-section="secrets">`)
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
	b.WriteString(`<form data-doro-form="protected_secret" data-doro-kind="protected_secret">
  <div class="row"><input type="text" name="secret_key" placeholder="环境变量名（如 OPENAI_API_KEY）"><input type="password" name="secret_value" autocomplete="off" placeholder="受保护凭据值"><button type="submit">写入凭据</button></div>
</form></div>`)

	if len(proj.ConfigHistory) > 0 {
		b.WriteString(`<h2>配置历史与回退</h2><div class="card" data-section="history">`)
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
		b.WriteString(`</div>`)
	}
}

func selectedAttr(cond bool) string {
	if cond {
		return " selected"
	}
	return ""
}

func renderSystemMemoryBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<h1>记忆（系统 App）</h1>`)
	b.WriteString(`<p class="muted">核对主人原话出处、认知版本与按段交接历史 · 修订约定在下一轮生效</p>`)

	for _, c := range proj.Conflicts {
		if c.AppID == SystemAppMemoryID {
			fmt.Fprintf(b, `<div class="warn"><strong>认知版本冲突（草稿已保留）：</strong>对象 %s 期望 v%d，当前 v%d · 草稿：%s</div>`,
				html.EscapeString(c.ObjectID), c.ExpectedVersion, c.CurrentVersion, html.EscapeString(c.UserDraft))
		}
	}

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

	fmt.Fprintf(b, `<h2>长期约定（%d）</h2>`, len(activeAgreements))
	if len(activeAgreements) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期约定。</div></div>`)
	} else {
		for _, ag := range activeAgreements {
			hasSrc := strings.TrimSpace(ag.SourceMsgID) != ""
			badge := `<span class="badge-muted">待核验出处</span>`
			if hasSrc {
				badge = `<span class="badge">master 原话核验</span>`
			}
			fmt.Fprintf(b, `<div class="card" data-agreement-id="%s">
  <div><strong>%s</strong> %s</div>
  <div class="quote">原话（<code>%s</code>）：“%s”</div>
  <div class="actions">`,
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
			fmt.Fprintf(b, `<button type="button" data-doro-action="agreement.remove" data-doro-target="%s">撤回约定</button></div></div>`,
				html.EscapeString(ag.ID))
		}
	}

	fmt.Fprintf(b, `<h2>长期认知（%d · 存储版本 v%d）</h2>`, len(activeCognitions), proj.Dream.CognitionStoreVersion)
	if len(activeCognitions) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期认知。</div></div>`)
	} else {
		for _, cg := range activeCognitions {
			pinTag := ""
			if cg.Pinned {
				pinTag = ` <span class="badge">已置顶</span>`
			}
			fmt.Fprintf(b, `<div class="card" data-cognition-id="%s" data-version="%d">
  <div>%s <span class="badge-muted">v%d</span>%s</div>`,
				html.EscapeString(cg.ID), cg.Version, html.EscapeString(cg.Text), cg.Version, pinTag)
			if len(cg.History) > 0 {
				last := cg.History[len(cg.History)-1]
				fmt.Fprintf(b, `<div class="muted">最近修订：v%d · 来源 %s · %s</div>`,
					last.Version, html.EscapeString(last.Source), html.EscapeString(last.Reason))
			}
			fmt.Fprintf(b, `<form data-doro-form="cognition.update" data-doro-target="%s" style="margin-top:8px">
    <input type="hidden" name="_expected_version" value="%d">
    <div class="row"><input type="text" name="text" value="%s" data-doro-draft="true" style="flex:1"><button type="submit">保存修订</button><button type="button" data-doro-action="cognition.remove" data-doro-target="%s">删除</button></div>
  </form></div>`,
				html.EscapeString(cg.ID), cg.Version, html.EscapeString(cg.Text), html.EscapeString(cg.ID))
		}
	}

	if len(proj.Segments) > 0 {
		fmt.Fprintf(b, `<h2>按段历史与封存交接（%d）</h2>`, len(proj.Segments))
		for _, seg := range proj.Segments {
			fmt.Fprintf(b, `<div class="card" data-segment-id="%s">
  <div class="row"><code>%s</code><span class="badge-muted">%s · %s</span></div>`,
				html.EscapeString(seg.SegmentID), html.EscapeString(seg.SegmentID), html.EscapeString(seg.Ref), html.EscapeString(string(seg.Status)))
			if seg.Handoff != nil && strings.TrimSpace(seg.Handoff.Summary) != "" {
				fmt.Fprintf(b, `<div class="muted">交接（%s）：%s</div>`,
					html.EscapeString(seg.Handoff.Source), html.EscapeString(seg.Handoff.Summary))
			}
			b.WriteString(`</div>`)
		}
	}
}

func renderSystemScheduleBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<h1>日程与反射（系统 App）</h1>`)
	b.WriteString(`<p class="muted">无模型时提醒与持久反射照常独立运行 · 支持暂停、试跑、命中原因核查与撤销</p>`)

	b.WriteString(`<form class="card" data-doro-form="reminder.add" data-section="reminder-add">
  <div class="row"><input type="text" name="text" placeholder="新提醒内容" data-doro-draft="true" style="flex:1"><input type="text" name="when" value="+30m" style="width:110px"><button type="submit" class="primary">添加提醒</button></div>
</form>`)

	fmt.Fprintf(b, `<h2>提醒（%d）</h2>`, len(proj.Reminders))
	if len(proj.Reminders) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无提醒。</div></div>`)
	} else {
		for _, rem := range proj.Reminders {
			sched := rem.FireAt.Format("2006-01-02 15:04")
			if strings.TrimSpace(rem.CronExpr) != "" {
				sched = rem.CronExpr + " · 下次 " + sched
			}
			fmt.Fprintf(b, `<div class="card" data-reminder-id="%s">
  <div class="row"><strong>%s</strong><span class="badge-muted">%s</span></div>
  <div class="muted">%s</div>
  <div class="actions">`,
				html.EscapeString(rem.ID), html.EscapeString(rem.Text), html.EscapeString(string(rem.Status)), html.EscapeString(sched))
			switch rem.Status {
			case model.ReminderActive:
				fmt.Fprintf(b, `<button type="button" data-doro-action="reminder.pause" data-doro-target="%s">暂停</button>`, html.EscapeString(rem.ID))
			case model.ReminderPaused:
				fmt.Fprintf(b, `<button type="button" data-doro-action="reminder.resume" data-doro-target="%s">恢复</button>`, html.EscapeString(rem.ID))
			}
			if rem.Status != model.ReminderCancelled {
				fmt.Fprintf(b, `<button type="button" data-doro-action="reminder.delete" data-doro-target="%s">取消</button>`, html.EscapeString(rem.ID))
			}
			b.WriteString(`</div></div>`)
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

	fmt.Fprintf(b, `<h2>持久反射规则（%d）</h2>`, len(proj.ReflexRules))
	if len(proj.ReflexRules) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无持久反射规则。</div></div>`)
	} else {
		for _, rule := range proj.ReflexRules {
			fmt.Fprintf(b, `<div class="card" data-reflex-id="%s" data-version="%d">
  <div class="row"><strong>%s</strong><span class="badge">v%d · %s</span></div>
  <div class="muted">触发：%s · 命中次数：%d</div>`,
				html.EscapeString(rule.ID), rule.Version, html.EscapeString(rule.Name), rule.Version, html.EscapeString(string(rule.Status)),
				html.EscapeString(string(rule.Trigger.Kind)), rule.FireCount)
			if rule.BlockedReason != "" {
				fmt.Fprintf(b, `<div class="warn">阻塞原因：%s</div>`, html.EscapeString(rule.BlockedReason))
			}
			fmt.Fprintf(b, `<div class="actions">
    <button type="button" data-doro-action="reflex.test_run" data-doro-target="%s">试跑</button>
    <button type="button" data-doro-action="reflex.pause" data-doro-target="%s">暂停</button>
    <button type="button" data-doro-action="reflex.resume" data-doro-target="%s">恢复</button>
    <button type="button" data-doro-action="reflex.revoke" data-doro-target="%s">撤销</button>
  </div></div>`,
				html.EscapeString(rule.ID), html.EscapeString(rule.ID), html.EscapeString(rule.ID), html.EscapeString(rule.ID))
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

	if len(proj.Candidates) > 0 {
		fmt.Fprintf(b, `<h2>反射候选（%d · 未启用不执行）</h2>`, len(proj.Candidates))
		for _, cand := range proj.Candidates {
			fmt.Fprintf(b, `<div class="card" data-candidate-id="%s">
  <div class="row"><strong>%s</strong><span class="badge-muted">%s · 仅候选</span></div>
  <div class="muted">%s</div>
</div>`,
				html.EscapeString(cand.ID), html.EscapeString(cand.Title), html.EscapeString(string(cand.Status)), html.EscapeString(cand.Summary))
		}
	}
}

func renderSystemBoardBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<h1>任务看板（系统 App）</h1>`)
	b.WriteString(`<p class="muted">任务状态由 Core 权威持有 · 取消操作立即走控制路径，不等待模型回复</p>`)

	if len(proj.Tasks) == 0 && len(proj.Base.Tasks) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无受管任务。</div></div>`)
		return
	}
	if len(proj.Tasks) > 0 {
		for _, t := range proj.Tasks {
			fmt.Fprintf(b, `<div class="card" data-task-id="%s" data-version="%d">
  <div class="row"><strong>%s</strong><span class="badge">%s</span></div>
  <div class="muted">ID: <code>%s</code> · v%d · 来源: %s</div>
  <div class="actions"><button type="button" data-doro-action="task.cancel" data-doro-target="%s">立即取消任务</button></div>
</div>`,
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.Title), html.EscapeString(t.Status),
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.UpdatedBy), html.EscapeString(t.ID))
		}
		return
	}
	for _, t := range proj.Base.Tasks {
		fmt.Fprintf(b, `<div class="card" data-task-id="%s">
  <div class="row"><strong>%s</strong><span class="badge">%s</span></div>
  <div class="muted">ID: <code>%s</code></div>
  <div class="actions"><button type="button" data-doro-action="task.cancel" data-doro-target="%s">立即取消任务</button></div>
</div>`,
			html.EscapeString(t.ID), html.EscapeString(t.Title), html.EscapeString(t.Status), html.EscapeString(t.ID), html.EscapeString(t.ID))
	}
}
