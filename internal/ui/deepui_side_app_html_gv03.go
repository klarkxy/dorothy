package ui

import (
	"encoding/json"
	"fmt"
	"html"
	"sort"
	"strings"

	"dorothy/internal/model"
)

// RenderDeepViewSideAppHTML renders the host-controlled, strictly offline,
// self-contained HTML template for an expanded DeepUI side WebView App (GV-03).
//
// Security invariants (D166, GV-03-2):
//   - Strict Content-Security-Policy blocks all external network requests,
//     frames, forms, base overrides, and remote images/scripts.
//   - Consumes ONLY Go-validated DeepViewComputedProjection data (never raw
//     model HTML or arbitrary URLs). All server-rendered strings are escaped
//     via html.EscapeString, and all client-side DOM updates use textContent /
//     createElement (zero innerHTML from data).
//   - Communicates exclusively through window.mygo.call("dorothyDeepView.Dispatch", ...)
//     sending typed control/filter/sort/select payloads + (view_id, generation,
//     origin, channel_token). Never invokes dorothySystem.Dispatch or
//     dorothyKanban.Dispatch.
func RenderDeepViewSideAppHTML(proj DeepViewComputedProjection, boot DeepViewSideBootstrap, dark bool) string {
	bg, surface, surface2, fg, muted, line, accent, accentSoft, warnBg, warnFg :=
		"#FAF7F4", "#FFFFFF", "#F3EDF0", "#2B2127", "#65565F", "#E6DCE2", "#A83862", "rgba(168,56,98,0.12)", "rgba(176,112,20,0.12)", "#8A5A10"
	if dark {
		bg, surface, surface2, fg, muted, line, accent, accentSoft, warnBg, warnFg =
			"#161317", "#1F1A20", "#29222B", "#F1E9ED", "#C2B3BC", "#352C38", "#E58AAA", "rgba(229,138,170,0.18)", "rgba(224,168,75,0.16)", "#E0A84B"
	}

	fontSize := proj.FontSize
	if fontSize <= 0 {
		fontSize = model.DefaultFontSize
	}
	pageTitle := strings.TrimSpace(proj.Title)
	if pageTitle == "" {
		pageTitle = "卡片详情"
	}

	projJSON := safeEmbedJSON(proj)
	bootJSON := safeEmbedJSON(boot)
	ssrBody := renderDeepViewSSRBody(proj)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN" data-theme="%s">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'none'; connect-src 'none'; frame-src 'none'; form-action 'none'; base-uri 'none'">
<title>Dorothy DeepUI View - %s</title>
<style>
  :root {
    --dv-bg: %s;
    --dv-surface: %s;
    --dv-surface2: %s;
    --dv-fg: %s;
    --dv-muted: %s;
    --dv-line: %s;
    --dv-accent: %s;
    --dv-accent-soft: %s;
    --dv-warn-bg: %s;
    --dv-warn-fg: %s;
    --dv-font-size: %dpx;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 14px 16px 24px;
    background: var(--dv-bg);
    color: var(--dv-fg);
    font: var(--dv-font-size)/1.55 system-ui, -apple-system, "Segoe UI", sans-serif;
  }
  .dv-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    align-items: center;
    padding: 8px 11px;
    margin-bottom: 12px;
    border-radius: 10px;
    background: var(--dv-surface);
    border: 1px solid var(--dv-line);
    font-size: 12px;
    color: var(--dv-muted);
  }
  .dv-pill {
    display: inline-block;
    padding: 2px 8px;
    border-radius: 999px;
    background: var(--dv-accent-soft);
    color: var(--dv-accent);
    font-weight: 600;
    font-size: 11px;
  }
  .dv-pill-warn {
    background: var(--dv-warn-bg);
    color: var(--dv-warn-fg);
  }
  .dv-stack { display: flex; flex-direction: column; gap: 12px; }
  .dv-row { display: flex; flex-wrap: wrap; gap: 10px; align-items: stretch; }
  .dv-row > * { flex: 1 1 160px; min-width: 0; }
  .dv-card {
    background: var(--dv-surface);
    border: 1px solid var(--dv-line);
    border-radius: 12px;
    padding: 12px;
  }
  .dv-metric-label { font-size: 12px; color: var(--dv-muted); }
  .dv-metric-val { font-size: 22px; font-weight: 700; font-variant-numeric: tabular-nums; margin-top: 2px; }
  .dv-control { display: flex; flex-direction: column; gap: 6px; }
  .dv-control-head { display: flex; justify-content: space-between; font-size: 12.5px; color: var(--dv-muted); }
  .dv-choices { display: flex; flex-wrap: wrap; gap: 6px; }
  .dv-btn {
    border: 1px solid var(--dv-line);
    background: var(--dv-surface);
    color: var(--dv-fg);
    border-radius: 8px;
    padding: 5px 11px;
    font: inherit;
    font-size: 12.5px;
    cursor: pointer;
  }
  .dv-btn-active {
    background: var(--dv-accent-soft);
    border-color: var(--dv-accent);
    color: var(--dv-accent);
    font-weight: 600;
  }
  .dv-btn-primary {
    background: var(--dv-accent);
    border-color: var(--dv-accent);
    color: #fff;
  }
  .dv-input, .dv-select {
    border: 1px solid var(--dv-line);
    background: var(--dv-bg);
    color: var(--dv-fg);
    border-radius: 8px;
    padding: 6px 9px;
    font: inherit;
    font-size: 12.5px;
  }
  .dv-table-tools {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    align-items: center;
    margin-bottom: 8px;
  }
  .dv-table-tools .dv-input { flex: 1 1 160px; min-width: 120px; }
  table.dv-table { width: 100%%; border-collapse: collapse; font-size: 12.5px; }
  table.dv-table th, table.dv-table td {
    text-align: left;
    padding: 7px 8px;
    border-bottom: 1px solid var(--dv-line);
    font-variant-numeric: tabular-nums;
  }
  table.dv-table th button {
    border: none;
    background: none;
    color: var(--dv-muted);
    font: inherit;
    font-weight: 600;
    cursor: pointer;
    padding: 0;
  }
  table.dv-table tr.dv-row-item { cursor: pointer; }
  table.dv-table tr.dv-row-item:hover { background: var(--dv-surface2); }
  table.dv-table tr.dv-row-selected { background: var(--dv-accent-soft); }
  .dv-unknown { color: var(--dv-muted); font-style: italic; }
  .dv-sel-bar {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
    margin-top: 8px;
    padding: 7px 10px;
    border-radius: 8px;
    background: var(--dv-surface2);
    font-size: 12px;
  }
  .dv-status-note {
    margin-top: 10px;
    font-size: 11.5px;
    color: var(--dv-muted);
  }
</style>
</head>
<body>
<div id="doro-deepview-root" data-generated-view-id="%s" data-snapshot-id="%s" data-presentation-rev="%d">%s</div>
<script>
(function() {
  "use strict";
  var boot = %s;
  var state = %s;
  window.__dorothyDeepViewBoot = boot;
  window.__dorothyDeepViewState = state;

  function dispatchHost(payload) {
    var msg = Object.assign({
      view_id: boot.view_id,
      generation: boot.generation,
      origin: boot.origin,
      channel_token: boot.channel_token,
      generated_view_id: boot.generated_view_id,
      snapshot_id: boot.snapshot_id
    }, payload || {});
    var raw = JSON.stringify(msg);
    if (window.mygo && typeof window.mygo.call === "function") {
      return Promise.resolve(window.mygo.call("dorothyDeepView.Dispatch", raw)).then(handleReply);
    }
    if (window.__dorothyDeepViewBridge && typeof window.__dorothyDeepViewBridge.dispatch === "function") {
      return Promise.resolve(window.__dorothyDeepViewBridge.dispatch(raw)).then(handleReply);
    }
    return Promise.resolve(null);
  }

  function handleReply(raw) {
    if (!raw) return null;
    var parsed = typeof raw === "string" ? JSON.parse(raw) : raw;
    if (parsed && parsed.ok && parsed.projection) {
      applyUpdate(parsed.projection);
    }
    return parsed;
  }

  function applyTheme(p) {
    if (!p) return;
    var root = document.documentElement;
    root.setAttribute("data-theme", p.dark ? "dark" : "light");
    if (p.font_size && p.font_size > 0) {
      root.style.setProperty("--dv-font-size", p.font_size + "px");
    }
    if (p.dark) {
      root.style.setProperty("--dv-bg", "#161317");
      root.style.setProperty("--dv-surface", "#1F1A20");
      root.style.setProperty("--dv-surface2", "#29222B");
      root.style.setProperty("--dv-fg", "#F1E9ED");
      root.style.setProperty("--dv-muted", "#C2B3BC");
      root.style.setProperty("--dv-line", "#352C38");
      root.style.setProperty("--dv-accent", "#E58AAA");
      root.style.setProperty("--dv-accent-soft", "rgba(229,138,170,0.18)");
    } else {
      root.style.setProperty("--dv-bg", "#FAF7F4");
      root.style.setProperty("--dv-surface", "#FFFFFF");
      root.style.setProperty("--dv-surface2", "#F3EDF0");
      root.style.setProperty("--dv-fg", "#2B2127");
      root.style.setProperty("--dv-muted", "#65565F");
      root.style.setProperty("--dv-line", "#E6DCE2");
      root.style.setProperty("--dv-accent", "#A83862");
      root.style.setProperty("--dv-accent-soft", "rgba(168,56,98,0.12)");
    }
  }

  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  }

  function renderProjection(p) {
    var container = document.getElementById("doro-deepview-root");
    if (!container || !p) return;
    var scrollY = window.scrollY || 0;
    container.setAttribute("data-generated-view-id", p.generated_view_id || "");
    container.setAttribute("data-snapshot-id", p.snapshot_id || "");
    container.setAttribute("data-presentation-rev", String(p.presentation_rev || 1));

    var frag = document.createDocumentFragment();
    var meta = el("div", "dv-meta");
    meta.appendChild(el("span", "dv-pill", p.trust_level === "host_verified" ? "已核验快照" : (p.degraded ? "降级只读" : "静态视图")));
    meta.appendChild(el("span", "", "ID: " + (p.generated_view_id || "")));
    meta.appendChild(el("span", "", "快照: " + (p.snapshot_id || "")));
    meta.appendChild(el("span", "", "展示 v" + String(p.presentation_rev || 1)));
    meta.appendChild(el("span", "", "数据时间: " + (p.observed_at_label || "—")));
    frag.appendChild(meta);

    if (p.degraded || !p.layout || !p.layout.root) {
      var fallback = el("div", "dv-card");
      fallback.appendChild(el("div", "", p.redacted_summary || "当前视图已降级为只读摘要。"));
      frag.appendChild(fallback);
    } else {
      frag.appendChild(renderNode(p.layout.root, p, "root"));
    }

    var note = el("div", "dv-status-note", "离线本地交互 · 修改筛选或排序不改写历史快照，不触发新查询");
    frag.appendChild(note);

    container.textContent = "";
    container.appendChild(frag);
    if (scrollY > 0) window.scrollTo(0, scrollY);
  }

  function findTableData(p, node, relPath) {
    if (!p || !p.tables) return null;
    if (node.node_id) {
      var byID = p.tables["id:" + node.node_id] || p.tables["decl:" + node.node_id] || p.tables[node.node_id];
      if (byID) return byID;
    }
    var byPath = p.tables["path:" + relPath];
    if (byPath) return byPath;
    var keys = Object.keys(p.tables);
    for (var i = 0; i < keys.length; i++) {
      if (p.tables[keys[i]].node_id === node.node_id) return p.tables[keys[i]];
    }
    return null;
  }

  function renderNode(node, p, relPath) {
    if (!node) return el("div");
    switch (node.type) {
      case "stack": {
        var box = el("div", "dv-stack");
        (node.children || []).forEach(function(ch, i) {
          box.appendChild(renderNode(ch, p, relPath + "/s" + i));
        });
        return box;
      }
      case "row": {
        var row = el("div", "dv-row");
        (node.children || []).forEach(function(ch, i) {
          row.appendChild(renderNode(ch, p, relPath + "/r" + i));
        });
        return row;
      }
      case "tabs": {
        var wrap = el("div", "dv-card dv-stack");
        var children = node.children || [];
        var tabsKey = node.stable_id ? ("decl:" + node.node_id) : ("path:" + relPath);
        var activeIdx = (p.tab_selected && (p.tab_selected[tabsKey] !== undefined ? p.tab_selected[tabsKey] : p.tab_selected["id:" + node.node_id])) || 0;
        if (activeIdx < 0 || activeIdx >= children.length) activeIdx = 0;
        var bar = el("div", "dv-choices");
        children.forEach(function(ch, idx) {
          var btn = el("button", idx === activeIdx ? "dv-btn dv-btn-active" : "dv-btn", ch.label || ("标签 " + (idx + 1)));
          btn.type = "button";
          btn.addEventListener("click", function() {
            dispatchHost({ kind: "set_tab", tabs_id: node.node_id || tabsKey, tab_index: idx });
          });
          bar.appendChild(btn);
        });
        wrap.appendChild(bar);
        if (children[activeIdx]) {
          wrap.appendChild(renderNode(children[activeIdx], p, relPath + "/t" + activeIdx));
        }
        return wrap;
      }
      case "text":
        return el("div", "", node.text || "");
      case "callout":
        return el("div", "dv-card", node.text || "");
      case "badge":
        return el("span", "dv-pill", node.text || "");
      case "metric": {
        var m = el("div", "dv-card");
        m.appendChild(el("div", "dv-metric-label", node.label || ""));
        var valStr = node.unknown ? "未知" : ((node.value && node.value.display) ? node.value.display : "—");
        if (!node.unknown && node.unit) valStr += " " + node.unit;
        m.appendChild(el("div", "dv-metric-val", valStr));
        if (node.caption) m.appendChild(el("div", "dv-metric-label", node.caption));
        return m;
      }
      case "progress": {
        var pr = el("div", "dv-card");
        var pct = (node.percent && node.percent.display) ? node.percent.display + "%%" : (node.value_label || "");
        pr.appendChild(el("div", "dv-control-head", (node.label || "") + " " + pct));
        return pr;
      }
      case "slider":
      case "number": {
        var ctrl = el("div", "dv-card dv-control");
        var curVal = (node.value && node.value.num !== undefined && node.value.num !== null) ? node.value.num : 0;
        var head = el("div", "dv-control-head");
        head.appendChild(el("span", "", node.label || node.node_id));
        head.appendChild(el("strong", "", String(curVal) + (node.unit ? " " + node.unit : "")));
        ctrl.appendChild(head);
        var inp = document.createElement("input");
        inp.type = node.type === "slider" ? "range" : "number";
        inp.value = String(curVal);
        if (node.control && node.control.constraint) {
          if (node.control.constraint.min !== undefined) inp.min = String(node.control.constraint.min);
          if (node.control.constraint.max !== undefined) inp.max = String(node.control.constraint.max);
          if (node.control.constraint.step !== undefined) inp.step = String(node.control.constraint.step);
        }
        inp.addEventListener("change", function() {
          var num = Number(inp.value);
          if (!Number.isFinite(num)) return;
          dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "number", num: num, display: String(num) } });
        });
        ctrl.appendChild(inp);
        return ctrl;
      }
      case "choice": {
        var cWrap = el("div", "dv-card dv-control");
        cWrap.appendChild(el("div", "dv-control-head", node.label || node.node_id));
        var curDisp = (p.values && p.values[node.node_id]) ? p.values[node.node_id].str : "";
        var btns = el("div", "dv-choices");
        (node.options || []).forEach(function(opt) {
          var optVal = opt.value && opt.value.str !== undefined ? opt.value.str : opt.label;
          var btn = el("button", optVal === curDisp ? "dv-btn dv-btn-active" : "dv-btn", opt.label);
          btn.type = "button";
          btn.addEventListener("click", function() {
            dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "string", str: optVal, display: optVal } });
          });
          btns.appendChild(btn);
        });
        cWrap.appendChild(btns);
        return cWrap;
      }
      case "toggle": {
        var tWrap = el("label", "dv-card dv-control");
        var chk = document.createElement("input");
        chk.type = "checkbox";
        chk.checked = Boolean(node.value && node.value.bool);
        chk.addEventListener("change", function() {
          dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "bool", bool: chk.checked, display: String(chk.checked) } });
        });
        tWrap.appendChild(chk);
        tWrap.appendChild(el("span", "", node.label || node.node_id));
        return tWrap;
      }
      case "input": {
        var iWrap = el("div", "dv-card dv-control");
        iWrap.appendChild(el("div", "dv-control-head", node.label || node.node_id));
        var txt = el("input", "dv-input");
        txt.type = "text";
        txt.value = (node.value && node.value.str) ? node.value.str : "";
        txt.addEventListener("change", function() {
          dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "string", str: txt.value, display: txt.value } });
        });
        iWrap.appendChild(txt);
        return iWrap;
      }
      case "table": {
        var td = findTableData(p, node, relPath);
        if (!td) return el("div");
        var tCard = el("div", "dv-card");
        var tools = el("div", "dv-table-tools");
        var colSel = el("select", "dv-select");
        colSel.appendChild(new Option("全部列", ""));
        (td.columns || []).forEach(function(col) {
          var opt = new Option(col.label || col.key, col.key);
          if (td.filter_column_key === col.key) opt.selected = true;
          colSel.appendChild(opt);
        });
        var filterIn = el("input", "dv-input");
        filterIn.type = "text";
        filterIn.placeholder = "离线筛选…";
        filterIn.value = td.filter_value || "";
        var applyFilter = function() {
          dispatchHost({ kind: "set_table_filter", table_id: td.table_key, column_key: colSel.value, query: filterIn.value });
        };
        colSel.addEventListener("change", applyFilter);
        filterIn.addEventListener("change", applyFilter);
        tools.appendChild(colSel);
        tools.appendChild(filterIn);
        if (td.filter_value) {
          var clrBtn = el("button", "dv-btn", "清除");
          clrBtn.type = "button";
          clrBtn.addEventListener("click", function() {
            dispatchHost({ kind: "set_table_filter", table_id: td.table_key, column_key: "", query: "" });
          });
          tools.appendChild(clrBtn);
        }
        tCard.appendChild(tools);

        var tbl = el("table", "dv-table");
        var thead = document.createElement("thead");
        var htr = document.createElement("tr");
        (td.columns || []).forEach(function(col, ci) {
          var th = document.createElement("th");
          var lbl = col.label || col.key;
          if (td.sortable && td.sort_column_index === ci) {
            lbl += td.sort_asc ? " ↑" : " ↓";
          }
          if (td.sortable) {
            var sBtn = el("button", "", lbl);
            sBtn.type = "button";
            sBtn.addEventListener("click", function() {
              var nextAsc = td.sort_column_index === ci ? !td.sort_asc : true;
              dispatchHost({ kind: "set_table_sort", table_id: td.table_key, column_key: col.key, asc: nextAsc });
            });
            th.appendChild(sBtn);
          } else {
            th.textContent = lbl;
          }
          htr.appendChild(th);
        });
        thead.appendChild(htr);
        tbl.appendChild(thead);

        var tbody = document.createElement("tbody");
        (td.visible_rows || []).forEach(function(r) {
          var tr = el("tr", r.selected ? "dv-row-item dv-row-selected" : "dv-row-item");
          tr.setAttribute("data-row-id", r.row_id || "");
          (r.cells || []).forEach(function(cell) {
            var tdEl = document.createElement("td");
            if (cell.unknown) {
              tdEl.appendChild(el("span", "dv-unknown", cell.display || "未知"));
            } else if (cell.badge_text) {
              tdEl.appendChild(el("span", "dv-pill", cell.badge_text));
            } else {
              tdEl.textContent = cell.display || "";
            }
            tr.appendChild(tdEl);
          });
          tr.addEventListener("click", function() {
            dispatchHost({ kind: "select_row", table_id: td.table_key, row_id: r.row_id, clear_selection: Boolean(r.selected) });
          });
          tbody.appendChild(tr);
        });
        tbl.appendChild(tbody);
        tCard.appendChild(tbl);

        if (td.selected_row_id) {
          var selBar = el("div", "dv-sel-bar");
          selBar.appendChild(el("span", "", "已选中：" + td.selected_row_id));
          var quoteBtn = el("button", "dv-btn", "引用到草稿");
          quoteBtn.type = "button";
          quoteBtn.addEventListener("click", function() {
            dispatchHost({ kind: "propose_draft", table_id: td.table_key, row_id: td.selected_row_id });
          });
          selBar.appendChild(quoteBtn);
          tCard.appendChild(selBar);
        }
        return tCard;
      }
      case "steps": {
        var stCard = el("div", "dv-card dv-stack");
        (node.step_items || []).forEach(function(item) {
          stCard.appendChild(el("div", "", (item.label || "") + (item.detail ? " · " + item.detail : "")));
        });
        return stCard;
      }
      case "options": {
        var oWrap = el("div", "dv-choices");
        (node.options || []).forEach(function(opt) {
          var btn = el("button", "dv-btn", opt.label);
          btn.type = "button";
          btn.addEventListener("click", function() {
            dispatchHost({ kind: "propose_draft", control_id: node.node_id, value: { kind: "string", str: opt.label, display: opt.label } });
          });
          oWrap.appendChild(btn);
        });
        return oWrap;
      }
      case "submit": {
        var sBtn = el("button", "dv-btn dv-btn-primary", node.label || "填入输入框");
        sBtn.type = "button";
        sBtn.addEventListener("click", function() {
          dispatchHost({ kind: "propose_draft", control_id: node.node_id });
        });
        return sBtn;
      }
      default:
        return el("div");
    }
  }

  function applyUpdate(nextProj) {
    if (!nextProj) return false;
    state = nextProj;
    window.__dorothyDeepViewState = nextProj;
    boot.presentation_rev = nextProj.presentation_rev || boot.presentation_rev;
    applyTheme(nextProj);
    renderProjection(nextProj);
    return true;
  }

  window.__dorothyDeepViewDispatch = dispatchHost;
  window.__dorothyDeepViewApplyUpdate = applyUpdate;
  applyTheme(state);
  renderProjection(state);
})();
</script>
</body>
</html>`,
		html.EscapeString(proj.Theme),
		html.EscapeString(pageTitle),
		bg, surface, surface2, fg, muted, line, accent, accentSoft, warnBg, warnFg, fontSize,
		html.EscapeString(proj.GeneratedViewID),
		html.EscapeString(proj.SnapshotID),
		proj.PresentationRev,
		ssrBody,
		bootJSON,
		projJSON,
	)
}

// renderDeepViewSSRBody renders escaped initial static HTML inside
// #doro-deepview-root so offline HTML inspection tests and no-JS snapshots see
// the exact Go-computed values, row order, unknown markers, and selected row.
func renderDeepViewSSRBody(proj DeepViewComputedProjection) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<div class="dv-meta"><span class="dv-pill">%s</span><span>ID: %s</span><span>快照: %s</span><span>展示 v%d</span><span>数据时间: %s</span></div>`,
		html.EscapeString(humanizeDeepViewTrust(proj.TrustLevel)),
		html.EscapeString(proj.GeneratedViewID),
		html.EscapeString(proj.SnapshotID),
		proj.PresentationRev,
		html.EscapeString(proj.ObservedAtLabel),
	)
	if proj.Degraded {
		fmt.Fprintf(&b, `<div class="dv-card">%s</div>`, html.EscapeString(proj.RedactedSummary))
		return b.String()
	}
	if len(proj.Metrics) > 0 {
		keys := make([]string, 0, len(proj.Metrics))
		for k := range proj.Metrics {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString(`<div class="dv-row">`)
		for _, k := range keys {
			v := proj.Metrics[k]
			fmt.Fprintf(&b, `<div class="dv-card" data-metric="%s"><div class="dv-metric-label">%s</div><div class="dv-metric-val">%s</div></div>`,
				html.EscapeString(k), html.EscapeString(k), html.EscapeString(v))
		}
		b.WriteString(`</div>`)
	}
	for _, tKey := range proj.TableOrder {
		tbl := proj.Tables[tKey]
		fmt.Fprintf(&b, `<div class="dv-card" data-table-key="%s"><table class="dv-table"><thead><tr>`, html.EscapeString(tbl.TableKey))
		for _, col := range tbl.Columns {
			lbl := col.Label
			if lbl == "" {
				lbl = col.Key
			}
			fmt.Fprintf(&b, `<th>%s</th>`, html.EscapeString(lbl))
		}
		b.WriteString(`</tr></thead><tbody>`)
		for _, row := range tbl.VisibleRows {
			cls := "dv-row-item"
			if row.Selected {
				cls = "dv-row-item dv-row-selected"
			}
			fmt.Fprintf(&b, `<tr class="%s" data-row-id="%s" data-selected="%t">`,
				cls, html.EscapeString(row.RowID), row.Selected)
			for _, cell := range row.Cells {
				if cell.Unknown {
					fmt.Fprintf(&b, `<td><span class="dv-unknown">%s</span></td>`, html.EscapeString(cell.Display))
				} else {
					fmt.Fprintf(&b, `<td>%s</td>`, html.EscapeString(cell.Display))
				}
			}
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</tbody></table>`)
		if tbl.SelectedRowID != "" {
			fmt.Fprintf(&b, `<div class="dv-sel-bar"><span>已选中：%s</span></div>`, html.EscapeString(tbl.SelectedRowID))
		}
		b.WriteString(`</div>`)
	}
	return b.String()
}

// safeEmbedJSON marshals v to JSON and escapes characters that could prematurely
// terminate an inline <script> tag or HTML comment.
func safeEmbedJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	s := string(raw)
	s = strings.ReplaceAll(s, "<", `\u003c`)
	s = strings.ReplaceAll(s, ">", `\u003e`)
	s = strings.ReplaceAll(s, "&", `\u0026`)
	s = strings.ReplaceAll(s, "\u2028", `\u2028`)
	s = strings.ReplaceAll(s, "\u2029", `\u2029`)
	return s
}
