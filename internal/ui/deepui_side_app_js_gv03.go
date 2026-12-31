package ui

// deepViewSideAppScriptTemplate is the host-controlled, strictly offline JS
// runtime embedded inside RenderDeepViewSideAppHTML. It patches keyed DOM
// controls in place to preserve focus, cursor range, and uncommitted typing,
// supports single- and multi-select Choice lists, and dispatches strictly
// through dorothyDeepView.Dispatch (never dorothySystem or dorothyKanban).
const deepViewSideAppScriptTemplate = `(function() {
  "use strict";
  var boot = %s;
  var state = %s;
  var themeTokens = %s;
  var liveDrafts = Object.create(null);
  var mountedLayoutSig = "";
  window.__dorothyDeepViewBoot = boot;
  window.__dorothyDeepViewState = state;
  window.__dorothyDeepViewLiveDrafts = liveDrafts;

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
    var mode = p.dark ? "dark" : "light";
    root.setAttribute("data-theme", mode);
    if (p.font_size && p.font_size > 0) {
      root.style.setProperty("--doro-font-size", p.font_size + "px");
    }
    var vars = themeTokens && themeTokens[mode];
    if (vars) {
      for (var key in vars) {
        if (Object.prototype.hasOwnProperty.call(vars, key)) {
          root.style.setProperty(key, vars[key]);
        }
      }
    }
  }

  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  }

  function findByAttr(container, attr, val) {
    if (!container || !container.querySelectorAll) return null;
    var list = container.querySelectorAll("[" + attr + "]");
    for (var i = 0; i < list.length; i++) {
      if (list[i].getAttribute(attr) === val) return list[i];
    }
    return null;
  }

  function layoutSignature(p) {
    if (!p) return "";
    var tabs = p.tab_selected ? JSON.stringify(p.tab_selected) : "";
    return [
      p.generated_view_id || "",
      p.snapshot_id || "",
      String(p.presentation_rev || 1),
      p.degraded ? "deg" : "ok",
      tabs
    ].join("|");
  }

  function captureFocusSnapshot() {
    var active = document.activeElement;
    if (!active || !active.getAttribute) return null;
    var key = active.getAttribute("data-dv-key");
    if (!key) return null;
    var snap = { key: key, hasSelection: false, start: 0, end: 0, dir: "none" };
    if (typeof active.selectionStart === "number" && typeof active.selectionEnd === "number") {
      snap.hasSelection = true;
      snap.start = active.selectionStart;
      snap.end = active.selectionEnd;
      snap.dir = active.selectionDirection || "none";
    }
    if (active.tagName === "INPUT" && (active.type === "text" || active.type === "search" || active.type === "number")) {
      liveDrafts[key] = active.value;
    }
    return snap;
  }

  function restoreFocusSnapshot(container, snap) {
    if (!container || !snap || !snap.key) return;
    var target = findByAttr(container, "data-dv-key", snap.key);
    if (!target) return;
    if (typeof window.__dorothySyncTablistRovingTabindex === "function") {
      window.__dorothySyncTablistRovingTabindex(target);
    }
    if (document.activeElement !== target && typeof target.focus === "function") {
      target.focus({ preventScroll: true });
    }
    if (snap.hasSelection && typeof target.setSelectionRange === "function") {
      try {
        target.setSelectionRange(snap.start, snap.end, snap.dir);
      } catch (_) {}
    }
  }

  function extractChoiceList(val) {
    if (!val || val.kind !== "list" || !Array.isArray(val.list)) return [];
    var out = [];
    for (var i = 0; i < val.list.length; i++) {
      var it = val.list[i];
      if (!it) continue;
      if (it.str !== undefined && it.str !== null) out.push(String(it.str));
      else if (it.display !== undefined && it.display !== null) out.push(String(it.display));
    }
    return out;
  }

  function choiceOptionString(opt) {
    if (opt && opt.value) {
      if (opt.value.kind === "string" && opt.value.str !== undefined) return String(opt.value.str);
      if (opt.value.display !== undefined && opt.value.display !== "") return String(opt.value.display);
    }
    return opt && opt.label !== undefined ? String(opt.label) : "";
  }

  function isElementFocused(node) {
    return Boolean(node && document.activeElement === node);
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

  function safeDomID(raw) {
    var s = String(raw || "");
    var h = 2166136261;
    for (var i = 0; i < s.length; i++) {
      h ^= s.charCodeAt(i);
      h = Math.imul ? Math.imul(h, 16777619) : ((h * 16777619) | 0);
    }
    var suffix = (h >>> 0).toString(36);
    var base = s.replace(/[^a-zA-Z0-9_-]/g, "-").replace(/-+/g, "-").replace(/^-|-$/g, "");
    return (base || "id") + "-" + suffix;
  }

  function computeProgressMeta(node) {
    var minVal = 0;
    var maxVal = 100;
    var nowVal = null;
    if (node && node.percent && typeof node.percent.num === "number" && Number.isFinite(node.percent.num)) {
      nowVal = node.percent.num;
    } else if (node && node.percent && node.percent.display !== undefined && node.percent.display !== "") {
      var parsedPct = parseFloat(String(node.percent.display));
      if (Number.isFinite(parsedPct)) nowVal = parsedPct;
    } else if (node && node.value && typeof node.value.num === "number" && Number.isFinite(node.value.num)) {
      nowVal = node.value.num;
      if (node.max && typeof node.max.num === "number" && Number.isFinite(node.max.num) && node.max.num > 0) {
        maxVal = node.max.num;
      }
    }
    var hasNow = !Boolean(node && node.unknown) && nowVal !== null && Number.isFinite(nowVal);
    if (hasNow) {
      if (nowVal < minVal) nowVal = minVal;
      else if (nowVal > maxVal) nowVal = maxVal;
    }
    var pct = "";
    if (node && node.value_label) {
      pct = String(node.value_label);
    } else if (hasNow) {
      var pctNum = maxVal > 0 ? Math.round((nowVal / maxVal) * 100) : 0;
      pct = String(pctNum) + "%%";
    } else if (!Boolean(node && node.unknown) && node && node.percent && node.percent.display) {
      pct = String(node.percent.display) + "%%";
    }
    var label = (node && node.label) ? String(node.label) : "进度";
    var text = ((node && node.label) ? String(node.label) : "") + (pct ? " " + pct : "");
    return { min: minVal, max: maxVal, now: nowVal, hasNow: hasNow, label: label, text: text.trim() };
  }

  function buildTableRowsFragment(td) {
    var frag = document.createDocumentFragment();
    (td.visible_rows || []).forEach(function(r, ri) {
      var tr = el("tr", r.selected ? "dv-row-item dv-row-selected" : "dv-row-item");
      var rowKey = r.row_id || String(ri);
      tr.setAttribute("tabindex", "0");
      tr.setAttribute("aria-selected", r.selected ? "true" : "false");
      tr.setAttribute("data-dv-key", "table-row:" + td.table_key + ":" + rowKey);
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
      var toggleRow = function() {
        dispatchHost({ kind: "select_row", table_id: td.table_key, row_id: r.row_id, clear_selection: Boolean(r.selected) });
      };
      tr.addEventListener("click", toggleRow);
      tr.addEventListener("keydown", function(ev) {
        if (!ev || ev.ctrlKey || ev.metaKey || ev.altKey) return;
        if (ev.key === "Enter" || ev.key === " " || ev.key === "Spacebar") {
          ev.preventDefault();
          toggleRow();
        }
      });
      frag.appendChild(tr);
    });
    return frag;
  }

  function buildSelectionBar(td) {
    var selBar = el("div", "dv-sel-bar");
    selBar.appendChild(el("span", "", "已选中：" + td.selected_row_id));
    var quoteBtn = el("button", "dv-btn", "引用到草稿");
    quoteBtn.type = "button";
    quoteBtn.addEventListener("click", function() {
      dispatchHost({ kind: "propose_draft", table_id: td.table_key, row_id: td.selected_row_id });
    });
    selBar.appendChild(quoteBtn);
    return selBar;
  }

  function patchMountedInPlace(container, p) {
    var trustEl = findByAttr(container, "data-dv-meta-field", "trust");
    if (trustEl) trustEl.textContent = p.trust_level === "host_verified" ? "已核验快照" : (p.degraded ? "降级只读" : "静态视图");
    var revEl = findByAttr(container, "data-dv-meta-field", "rev");
    if (revEl) revEl.textContent = "展示 v" + String(p.presentation_rev || 1);
    var obsEl = findByAttr(container, "data-dv-meta-field", "obs");
    if (obsEl) obsEl.textContent = "数据时间: " + (p.observed_at_label || "—");

    function walkPatch(node, relPath) {
      if (!node) return;
      switch (node.type) {
        case "stack":
          (node.children || []).forEach(function(ch, i) { walkPatch(ch, relPath + "/s" + i); });
          return;
        case "row":
          (node.children || []).forEach(function(ch, i) { walkPatch(ch, relPath + "/r" + i); });
          return;
        case "tabs": {
          var children = node.children || [];
          var tabsKey = node.stable_id ? ("decl:" + node.node_id) : ("path:" + relPath);
          var activeIdx = (p.tab_selected && (p.tab_selected[tabsKey] !== undefined ? p.tab_selected[tabsKey] : p.tab_selected["id:" + node.node_id])) || 0;
          if (activeIdx < 0 || activeIdx >= children.length) activeIdx = 0;
          if (children[activeIdx]) walkPatch(children[activeIdx], relPath + "/t" + activeIdx);
          return;
        }
        case "text":
        case "callout":
        case "badge": {
          var tEl = findByAttr(container, "data-dv-key", "node:" + relPath);
          if (tEl) tEl.textContent = node.text || "";
          return;
        }
        case "metric": {
          var mEl = findByAttr(container, "data-dv-key", "metric-val:" + relPath);
          if (mEl) {
            var valStr = node.unknown ? "未知" : ((node.value && node.value.display) ? node.value.display : "—");
            if (!node.unknown && node.unit) valStr += " " + node.unit;
            mEl.textContent = valStr;
          }
          return;
        }
        case "progress": {
          var prEl = findByAttr(container, "data-dv-key", "progress:" + relPath);
          if (prEl) {
            var pm = computeProgressMeta(node);
            prEl.setAttribute("role", "progressbar");
            prEl.setAttribute("aria-valuemin", String(pm.min));
            prEl.setAttribute("aria-valuemax", String(pm.max));
            if (pm.hasNow) prEl.setAttribute("aria-valuenow", String(pm.now));
            else prEl.removeAttribute("aria-valuenow");
            prEl.setAttribute("aria-label", pm.label);
            var prText = prEl.querySelector("[data-dv-progress-text]");
            if (prText) prText.textContent = pm.text;
          }
          return;
        }
        case "slider":
        case "number": {
          var key = "ctrl:" + node.node_id;
          var valObj = (p.values && p.values[node.node_id]) || node.value;
          var curVal = (valObj && valObj.num !== undefined && valObj.num !== null) ? valObj.num : 0;
          var lblEl = findByAttr(container, "data-dv-key", "ctrl-val:" + node.node_id);
          if (lblEl) lblEl.textContent = String(curVal) + (node.unit ? " " + node.unit : "");
          var inp = findByAttr(container, "data-dv-key", key);
          if (inp && !isElementFocused(inp) && liveDrafts[key] === undefined) {
            inp.value = String(curVal);
          }
          return;
        }
        case "input": {
          var iKey = "ctrl:" + node.node_id;
          var iValObj = (p.values && p.values[node.node_id]) || node.value;
          var serverStr = (iValObj && iValObj.str !== undefined) ? String(iValObj.str) : "";
          var txtEl = findByAttr(container, "data-dv-key", iKey);
          if (txtEl && !isElementFocused(txtEl) && liveDrafts[iKey] === undefined) {
            txtEl.value = serverStr;
          }
          return;
        }
        case "toggle": {
          var bKey = "ctrl:" + node.node_id;
          var bValObj = (p.values && p.values[node.node_id]) || node.value;
          var chkEl = findByAttr(container, "data-dv-key", bKey);
          if (chkEl) chkEl.checked = Boolean(bValObj && bValObj.bool);
          return;
        }
        case "choice": {
          var isMulti = Boolean(node.control && node.control.constraint && node.control.constraint.multi);
          var cVal = (p.values && p.values[node.node_id]) || node.value;
          var selList = isMulti ? extractChoiceList(cVal) : [];
          var singleDisp = !isMulti && cVal ? (cVal.str !== undefined ? String(cVal.str) : String(cVal.display || "")) : "";
          (node.options || []).forEach(function(opt, oi) {
            var btn = findByAttr(container, "data-dv-key", "choice:" + node.node_id + ":" + oi);
            if (!btn) return;
            var optVal = choiceOptionString(opt);
            var active = isMulti ? (selList.indexOf(optVal) >= 0) : (optVal === singleDisp);
            btn.className = active ? "dv-btn dv-btn-active" : "dv-btn";
            btn.setAttribute("aria-pressed", active ? "true" : "false");
          });
          return;
        }
        case "table": {
          var td = findTableData(p, node, relPath);
          if (!td) return;
          var fKey = "table-filter:" + td.table_key;
          var fIn = findByAttr(container, "data-dv-key", fKey);
          if (fIn && !isElementFocused(fIn) && liveDrafts[fKey] === undefined) {
            fIn.value = td.filter_value || "";
          }
          var cSel = findByAttr(container, "data-dv-key", "table-col:" + td.table_key);
          if (cSel && !isElementFocused(cSel)) {
            cSel.value = td.filter_column_key || "";
          }
          var clrBtn = findByAttr(container, "data-dv-filter-clear", td.table_key);
          if (clrBtn) {
            clrBtn.style.display = td.filter_value ? "" : "none";
          }
          (td.columns || []).forEach(function(col, ci) {
            var sBtn = findByAttr(container, "data-dv-sort-btn", td.table_key + ":" + ci);
            if (!sBtn) return;
            var lbl = col.label || col.key;
            if (td.sortable && td.sort_column_index === ci) {
              lbl += td.sort_asc ? " ↑" : " ↓";
            }
            sBtn.textContent = lbl;
            var thEl = sBtn.parentElement;
            if (thEl && thEl.tagName === "TH") {
              if (td.sortable) {
                var sortVal = td.sort_column_index === ci ? (td.sort_asc ? "ascending" : "descending") : "none";
                thEl.setAttribute("aria-sort", sortVal);
              } else {
                thEl.removeAttribute("aria-sort");
              }
            }
          });
          var tbody = findByAttr(container, "data-dv-table-body", td.table_key);
          if (tbody) {
            tbody.textContent = "";
            tbody.appendChild(buildTableRowsFragment(td));
          }
          var selSlot = findByAttr(container, "data-dv-table-sel", td.table_key);
          if (selSlot) {
            selSlot.textContent = "";
            if (td.selected_row_id) {
              selSlot.appendChild(buildSelectionBar(td));
            }
          }
          return;
        }
      }
    }
    if (p.layout && p.layout.root) {
      walkPatch(p.layout.root, "root");
    }
  }

  function renderProjection(p) {
    var container = document.getElementById("doro-deepview-root");
    if (!container || !p) return;
    var scrollY = window.scrollY || 0;
    var focusSnap = captureFocusSnapshot();
    var nextSig = layoutSignature(p);

    container.setAttribute("data-generated-view-id", p.generated_view_id || "");
    container.setAttribute("data-snapshot-id", p.snapshot_id || "");
    container.setAttribute("data-presentation-rev", String(p.presentation_rev || 1));

    if (mountedLayoutSig && mountedLayoutSig === nextSig && findByAttr(container, "data-dv-mounted", "1")) {
      patchMountedInPlace(container, p);
      restoreFocusSnapshot(container, focusSnap);
      if (scrollY > 0) window.scrollTo(0, scrollY);
      return;
    }

    var frag = document.createDocumentFragment();
    var rootWrap = el("div", "dv-stack");
    rootWrap.setAttribute("data-dv-mounted", "1");

    var meta = el("div", "dv-meta");
    var trustEl = el("span", "dv-pill", p.trust_level === "host_verified" ? "已核验快照" : (p.degraded ? "降级只读" : "静态视图"));
    trustEl.setAttribute("data-dv-meta-field", "trust");
    meta.appendChild(trustEl);
    meta.appendChild(el("span", "", "ID: " + (p.generated_view_id || "")));
    meta.appendChild(el("span", "", "快照: " + (p.snapshot_id || "")));
    var revEl = el("span", "", "展示 v" + String(p.presentation_rev || 1));
    revEl.setAttribute("data-dv-meta-field", "rev");
    meta.appendChild(revEl);
    var obsEl = el("span", "", "数据时间: " + (p.observed_at_label || "—"));
    obsEl.setAttribute("data-dv-meta-field", "obs");
    meta.appendChild(obsEl);
    rootWrap.appendChild(meta);

    if (p.degraded || !p.layout || !p.layout.root) {
      var fallback = el("div", "dv-card");
      fallback.appendChild(el("div", "", p.redacted_summary || "当前视图已降级为只读摘要。"));
      rootWrap.appendChild(fallback);
    } else {
      rootWrap.appendChild(renderNode(p.layout.root, p, "root"));
    }

    rootWrap.appendChild(el("div", "dv-status-note", "离线本地交互 · 修改筛选或排序不改写历史快照，不触发新查询"));
    frag.appendChild(rootWrap);

    container.textContent = "";
    container.appendChild(frag);
    mountedLayoutSig = nextSig;
    restoreFocusSnapshot(container, focusSnap);
    if (scrollY > 0) window.scrollTo(0, scrollY);
  }

  function renderNode(node, p, relPath) {
    if (!node) return el("div");
    switch (node.type) {
      case "stack": {
        var box = el("div", "dv-stack");
        (node.children || []).forEach(function(ch, i) { box.appendChild(renderNode(ch, p, relPath + "/s" + i)); });
        return box;
      }
      case "row": {
        var row = el("div", "dv-row");
        (node.children || []).forEach(function(ch, i) { row.appendChild(renderNode(ch, p, relPath + "/r" + i)); });
        return row;
      }
      case "tabs": {
        var wrap = el("div", "dv-card dv-stack");
        var children = node.children || [];
        var tabsKey = node.stable_id ? ("decl:" + node.node_id) : ("path:" + relPath);
        var domPrefix = "dv-tabs-" + safeDomID(tabsKey);
        var activeIdx = (p.tab_selected && (p.tab_selected[tabsKey] !== undefined ? p.tab_selected[tabsKey] : p.tab_selected["id:" + node.node_id])) || 0;
        if (activeIdx < 0 || activeIdx >= children.length) activeIdx = 0;
        var bar = el("div", "dv-choices");
        bar.setAttribute("role", "tablist");
        bar.setAttribute("aria-label", node.label || "标签页");
        children.forEach(function(ch, idx) {
          var isActive = idx === activeIdx;
          var tabID = domPrefix + "-tab-" + idx;
          var panelID = domPrefix + "-panel-" + idx;
          var btn = el("button", isActive ? "dv-btn dv-btn-active" : "dv-btn", ch.label || ("标签 " + (idx + 1)));
          btn.type = "button";
          btn.id = tabID;
          btn.setAttribute("role", "tab");
          btn.setAttribute("aria-selected", isActive ? "true" : "false");
          btn.setAttribute("tabindex", isActive ? "0" : "-1");
          btn.setAttribute("aria-controls", panelID);
          btn.setAttribute("data-dv-key", "tab:" + tabsKey + ":" + idx);
          btn.addEventListener("click", function() {
            dispatchHost({ kind: "set_tab", tabs_id: node.node_id || tabsKey, tab_index: idx });
          });
          bar.appendChild(btn);
        });
        wrap.appendChild(bar);
        children.forEach(function(ch, idx) {
          var isActive = idx === activeIdx;
          var panel = el("div", "dv-tabpanel");
          panel.id = domPrefix + "-panel-" + idx;
          panel.setAttribute("role", "tabpanel");
          panel.setAttribute("aria-labelledby", domPrefix + "-tab-" + idx);
          if (isActive) {
            panel.appendChild(renderNode(ch, p, relPath + "/t" + idx));
          } else {
            panel.hidden = true;
          }
          wrap.appendChild(panel);
        });
        return wrap;
      }
      case "text": {
        var tx = el("div", "", node.text || "");
        tx.setAttribute("data-dv-key", "node:" + relPath);
        return tx;
      }
      case "callout": {
        var co = el("div", "dv-card", node.text || "");
        co.setAttribute("data-dv-key", "node:" + relPath);
        return co;
      }
      case "badge": {
        var bd = el("span", "dv-pill", node.text || "");
        bd.setAttribute("data-dv-key", "node:" + relPath);
        return bd;
      }
      case "metric": {
        var m = el("div", "dv-card");
        m.appendChild(el("div", "dv-metric-label", node.label || ""));
        var valStr = node.unknown ? "未知" : ((node.value && node.value.display) ? node.value.display : "—");
        if (!node.unknown && node.unit) valStr += " " + node.unit;
        var mv = el("div", "dv-metric-val", valStr);
        mv.setAttribute("data-dv-key", "metric-val:" + relPath);
        m.appendChild(mv);
        if (node.caption) m.appendChild(el("div", "dv-metric-label", node.caption));
        return m;
      }
      case "progress": {
        var pr = el("div", "dv-card");
        var pm = computeProgressMeta(node);
        pr.setAttribute("data-dv-key", "progress:" + relPath);
        pr.setAttribute("role", "progressbar");
        pr.setAttribute("aria-valuemin", String(pm.min));
        pr.setAttribute("aria-valuemax", String(pm.max));
        if (pm.hasNow) pr.setAttribute("aria-valuenow", String(pm.now));
        pr.setAttribute("aria-label", pm.label);
        var prHead = el("div", "dv-control-head", pm.text);
        prHead.setAttribute("data-dv-progress-text", "1");
        pr.appendChild(prHead);
        return pr;
      }
      case "slider":
      case "number": {
        var ctrl = el("div", "dv-card dv-control");
        var numKey = "ctrl:" + node.node_id;
        var numValObj = (p.values && p.values[node.node_id]) || node.value;
        var curVal = (numValObj && numValObj.num !== undefined && numValObj.num !== null) ? numValObj.num : 0;
        var head = el("div", "dv-control-head");
        head.appendChild(el("span", "", node.label || node.node_id));
        var strongVal = el("strong", "", String(curVal) + (node.unit ? " " + node.unit : ""));
        strongVal.setAttribute("data-dv-key", "ctrl-val:" + node.node_id);
        head.appendChild(strongVal);
        ctrl.appendChild(head);
        var inp = document.createElement("input");
        inp.type = node.type === "slider" ? "range" : "number";
        inp.setAttribute("data-dv-key", numKey);
        inp.value = liveDrafts[numKey] !== undefined ? liveDrafts[numKey] : String(curVal);
        if (node.control && node.control.constraint) {
          if (node.control.constraint.min !== undefined) inp.min = String(node.control.constraint.min);
          if (node.control.constraint.max !== undefined) inp.max = String(node.control.constraint.max);
          if (node.control.constraint.step !== undefined) inp.step = String(node.control.constraint.step);
        }
        inp.addEventListener("input", function() { liveDrafts[numKey] = inp.value; });
        inp.addEventListener("change", function() {
          var num = Number(inp.value);
          if (!Number.isFinite(num)) return;
          delete liveDrafts[numKey];
          dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "number", num: num, display: String(num) } });
        });
        ctrl.appendChild(inp);
        return ctrl;
      }
      case "choice": {
        var cWrap = el("div", "dv-card dv-control");
        cWrap.appendChild(el("div", "dv-control-head", node.label || node.node_id));
        var isMulti = Boolean(node.control && node.control.constraint && node.control.constraint.multi);
        var curChoiceVal = (p.values && p.values[node.node_id]) || node.value;
        var selectedList = isMulti ? extractChoiceList(curChoiceVal) : [];
        var curDisp = (!isMulti && curChoiceVal) ? (curChoiceVal.str !== undefined ? String(curChoiceVal.str) : String(curChoiceVal.display || "")) : "";
        var btns = el("div", "dv-choices");
        (node.options || []).forEach(function(opt, oi) {
          var optVal = choiceOptionString(opt);
          var isSelected = isMulti ? (selectedList.indexOf(optVal) >= 0) : (optVal === curDisp);
          var btn = el("button", isSelected ? "dv-btn dv-btn-active" : "dv-btn", opt.label);
          btn.type = "button";
          btn.setAttribute("data-dv-key", "choice:" + node.node_id + ":" + oi);
          btn.setAttribute("data-choice-multi", isMulti ? "1" : "0");
          btn.setAttribute("aria-pressed", isSelected ? "true" : "false");
          btn.addEventListener("click", function() {
            if (isMulti) {
              var liveVal = (state && state.values && state.values[node.node_id]) || node.value;
              var curList = extractChoiceList(liveVal);
              var idx = curList.indexOf(optVal);
              var nextList = curList.slice();
              if (idx >= 0) nextList.splice(idx, 1);
              else nextList.push(optVal);
              var items = nextList.map(function(itemStr) {
                return { kind: "string", str: itemStr, display: itemStr };
              });
              dispatchHost({
                kind: "set_control",
                control_id: node.node_id,
                value: { kind: "list", list: items, display: nextList.join(", ") }
              });
            } else {
              dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "string", str: optVal, display: optVal } });
            }
          });
          btns.appendChild(btn);
        });
        cWrap.appendChild(btns);
        return cWrap;
      }
      case "toggle": {
        var tWrap = el("label", "dv-card dv-control");
        var bValObj = (p.values && p.values[node.node_id]) || node.value;
        var chk = document.createElement("input");
        chk.type = "checkbox";
        chk.setAttribute("data-dv-key", "ctrl:" + node.node_id);
        chk.checked = Boolean(bValObj && bValObj.bool);
        chk.addEventListener("change", function() {
          dispatchHost({ kind: "set_control", control_id: node.node_id, value: { kind: "bool", bool: chk.checked, display: String(chk.checked) } });
        });
        tWrap.appendChild(chk);
        tWrap.appendChild(el("span", "", node.label || node.node_id));
        return tWrap;
      }
      case "input": {
        var iWrap = el("div", "dv-card dv-control");
        var iKey = "ctrl:" + node.node_id;
        var iValObj = (p.values && p.values[node.node_id]) || node.value;
        iWrap.appendChild(el("div", "dv-control-head", node.label || node.node_id));
        var txt = el("input", "dv-input");
        txt.type = "text";
        txt.setAttribute("data-dv-key", iKey);
        txt.value = liveDrafts[iKey] !== undefined ? liveDrafts[iKey] : ((iValObj && iValObj.str) ? iValObj.str : "");
        txt.addEventListener("input", function() { liveDrafts[iKey] = txt.value; });
        txt.addEventListener("change", function() {
          delete liveDrafts[iKey];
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
        var filterKey = "table-filter:" + td.table_key;
        var colSel = el("select", "dv-select");
        colSel.setAttribute("data-dv-key", "table-col:" + td.table_key);
        colSel.appendChild(new Option("全部列", ""));
        (td.columns || []).forEach(function(col) {
          var opt = new Option(col.label || col.key, col.key);
          if (td.filter_column_key === col.key) opt.selected = true;
          colSel.appendChild(opt);
        });
        var filterIn = el("input", "dv-input");
        filterIn.type = "text";
        filterIn.setAttribute("data-dv-key", filterKey);
        filterIn.placeholder = "离线筛选…";
        filterIn.value = liveDrafts[filterKey] !== undefined ? liveDrafts[filterKey] : (td.filter_value || "");
        filterIn.addEventListener("input", function() { liveDrafts[filterKey] = filterIn.value; });
        var applyFilter = function() {
          delete liveDrafts[filterKey];
          dispatchHost({ kind: "set_table_filter", table_id: td.table_key, column_key: colSel.value, query: filterIn.value });
        };
        colSel.addEventListener("change", applyFilter);
        filterIn.addEventListener("change", applyFilter);
        tools.appendChild(colSel);
        tools.appendChild(filterIn);
        var clrBtn = el("button", "dv-btn", "清除");
        clrBtn.type = "button";
        clrBtn.setAttribute("data-dv-filter-clear", td.table_key);
        clrBtn.style.display = td.filter_value ? "" : "none";
        clrBtn.addEventListener("click", function() {
          delete liveDrafts[filterKey];
          dispatchHost({ kind: "set_table_filter", table_id: td.table_key, column_key: "", query: "" });
        });
        tools.appendChild(clrBtn);
        tCard.appendChild(tools);

        var tbl = el("table", "dv-table");
        var thead = document.createElement("thead");
        var htr = document.createElement("tr");
        (td.columns || []).forEach(function(col, ci) {
          var th = document.createElement("th");
          var lbl = col.label || col.key;
          if (td.sortable && td.sort_column_index === ci) lbl += td.sort_asc ? " ↑" : " ↓";
          if (td.sortable) {
            var sortState = td.sort_column_index === ci ? (td.sort_asc ? "ascending" : "descending") : "none";
            th.setAttribute("aria-sort", sortState);
            var sBtn = el("button", "", lbl);
            sBtn.type = "button";
            sBtn.setAttribute("data-dv-sort-btn", td.table_key + ":" + ci);
            sBtn.addEventListener("click", function() {
              var curTd = (state && state.tables && state.tables[td.table_key]) || td;
              var nextAsc = curTd.sort_column_index === ci ? !curTd.sort_asc : true;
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
        tbody.setAttribute("data-dv-table-body", td.table_key);
        tbody.appendChild(buildTableRowsFragment(td));
        tbl.appendChild(tbody);
        tCard.appendChild(tbl);

        var selSlot = el("div", "");
        selSlot.setAttribute("data-dv-table-sel", td.table_key);
        if (td.selected_row_id) selSlot.appendChild(buildSelectionBar(td));
        tCard.appendChild(selSlot);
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

  if (typeof window.__dorothyBindTablistKeyboard === "function") {
    window.__dorothyBindTablistKeyboard(document, '[role="tab"][data-dv-key^="tab:"]', function(nextTab) {
      if (nextTab && typeof nextTab.click === "function") nextTab.click();
    });
  }
  window.__dorothyDeepViewDispatch = dispatchHost;
  window.__dorothyDeepViewApplyUpdate = applyUpdate;
  applyTheme(state);
  renderProjection(state);
})();`
