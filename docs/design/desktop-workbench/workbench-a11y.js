/**
 * Dorothy Desktop Workbench — Minimal Offline Keyboard Walkthrough Script
 *
 * Zero-dependency reference script loaded by docs/design/desktop-workbench/screens/*.html
 * so static offline previews support keyboard walkthroughs:
 *  - role="tablist": ArrowLeft / ArrowRight / Home / End roving tabindex + click panel switching
 *  - button[aria-expanded][aria-controls]: collapsible directory group toggle
 *  - role="switch": click / Space / Enter aria-checked toggle
 *  - Meta+K / Ctrl+K: focus directory search input or focus-mode reopen button
 *
 * Production WebView views own event handling and IPC dispatch via internal/ui/system_apps_html.go
 * (data-doro-* attributes and panel-* containers).
 */
(() => {
  "use strict";

  function activateTab(tablist, targetTab, moveFocus) {
    const tabs = Array.from(tablist.querySelectorAll('[role="tab"]'));
    tabs.forEach((tab) => {
      const selected = tab === targetTab;
      tab.setAttribute("aria-selected", selected ? "true" : "false");
      tab.setAttribute("tabindex", selected ? "0" : "-1");
      const panelId = tab.getAttribute("aria-controls");
      if (panelId) {
        const panel = document.getElementById(panelId);
        if (panel) {
          panel.hidden = !selected;
        }
      }
    });
    if (moveFocus) {
      targetTab.focus();
    }
  }

  document.querySelectorAll('[role="tablist"]').forEach((tablist) => {
    const tabs = Array.from(tablist.querySelectorAll('[role="tab"]'));
    if (!tabs.length) return;

    tabs.forEach((tab, idx) => {
      tab.addEventListener("click", () => activateTab(tablist, tab, false));
      tab.addEventListener("keydown", (event) => {
        let nextIdx = -1;
        if (event.key === "ArrowRight") {
          nextIdx = (idx + 1) % tabs.length;
        } else if (event.key === "ArrowLeft") {
          nextIdx = (idx - 1 + tabs.length) % tabs.length;
        } else if (event.key === "Home") {
          nextIdx = 0;
        } else if (event.key === "End") {
          nextIdx = tabs.length - 1;
        }
        if (nextIdx >= 0) {
          event.preventDefault();
          activateTab(tablist, tabs[nextIdx], true);
        }
      });
    });
  });

  document.querySelectorAll('button[aria-expanded][aria-controls]').forEach((btn) => {
    btn.addEventListener("click", () => {
      const expanded = btn.getAttribute("aria-expanded") === "true";
      const next = !expanded;
      btn.setAttribute("aria-expanded", next ? "true" : "false");
      const targetId = btn.getAttribute("aria-controls");
      if (targetId) {
        const target = document.getElementById(targetId);
        if (target) {
          target.hidden = !next;
        }
      }
    });
  });

  document.querySelectorAll('button[role="switch"]').forEach((sw) => {
    sw.addEventListener("click", () => {
      const checked = sw.getAttribute("aria-checked") === "true";
      const next = !checked;
      sw.setAttribute("aria-checked", next ? "true" : "false");
      sw.classList.toggle("bg-light-primary", next);
      sw.classList.toggle("bg-light-switch-off", !next);
      sw.classList.toggle("justify-end", next);
      sw.classList.toggle("justify-start", !next);
    });
  });

  document.addEventListener("keydown", (event) => {
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
      const target = document.querySelector('[aria-keyshortcuts*="Meta+K"]');
      if (target && typeof target.focus === "function") {
        event.preventDefault();
        target.focus();
      }
    }
  });
})();
