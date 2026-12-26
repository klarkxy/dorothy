/**
 * Dorothy Desktop Workbench — Minimal Offline Keyboard Walkthrough Script
 *
 * Zero-dependency reference script loaded by docs/design/desktop-workbench/screens/*.html
 * so static offline previews support keyboard walkthroughs:
 *  - role="tablist": ArrowLeft / ArrowRight / Home / End roving tabindex + click panel & visual class switching
 *  - button[aria-expanded][aria-controls]: collapsible directory group toggle + chevron icon sync
 *  - role="switch": click / Space / Enter aria-checked toggle (light & dark theme-aware)
 *  - Meta+K / Ctrl+K: focus directory search input or focus-mode reopen button
 *
 * Production WebView views own event handling and IPC dispatch via internal/ui/system_apps_html.go
 * (data-doro-* attributes and panel-* containers).
 */
(() => {
  "use strict";

  function computeTabStyleClasses(tabs) {
    const initialActive = tabs.find((t) => t.getAttribute("aria-selected") === "true") || tabs[0];
    const initialInactive = tabs.filter((t) => t !== initialActive);
    if (!initialActive || !initialInactive.length) {
      return { activeOnly: [], inactiveOnly: [], toggleLabelFontMedium: false };
    }

    const activeClasses = Array.from(initialActive.classList);
    const inactiveUnion = new Set();
    initialInactive.forEach((t) => {
      t.classList.forEach((cls) => inactiveUnion.add(cls));
    });

    const inactiveCommon = Array.from(initialInactive[0].classList).filter((cls) =>
      initialInactive.every((t) => t.classList.contains(cls))
    );

    const activeOnly = activeClasses.filter((cls) => !inactiveUnion.has(cls));
    const inactiveOnly = inactiveCommon.filter((cls) => !initialActive.classList.contains(cls));

    const activeLabel = initialActive.querySelector("span[data-design-text-token]");
    const inactiveLabels = initialInactive
      .map((t) => t.querySelector("span[data-design-text-token]"))
      .filter(Boolean);
    const toggleLabelFontMedium = Boolean(
      activeLabel &&
        inactiveLabels.length === initialInactive.length &&
        activeLabel.classList.contains("font-medium") &&
        inactiveLabels.every((lbl) => !lbl.classList.contains("font-medium"))
    );

    return { activeOnly, inactiveOnly, toggleLabelFontMedium };
  }

  function activateTab(tablist, targetTab, moveFocus, styles) {
    const tabs = Array.from(tablist.querySelectorAll('[role="tab"]'));
    tabs.forEach((tab) => {
      const selected = tab === targetTab;
      tab.setAttribute("aria-selected", selected ? "true" : "false");
      tab.setAttribute("tabindex", selected ? "0" : "-1");

      if (styles) {
        styles.activeOnly.forEach((cls) => tab.classList.toggle(cls, selected));
        styles.inactiveOnly.forEach((cls) => tab.classList.toggle(cls, !selected));
        if (styles.toggleLabelFontMedium) {
          const label = tab.querySelector("span[data-design-text-token]");
          if (label) {
            label.classList.toggle("font-medium", selected);
          }
        }
      }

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
    const styles = computeTabStyleClasses(tabs);

    tabs.forEach((tab, idx) => {
      tab.addEventListener("click", () => activateTab(tablist, tab, false, styles));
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
          activateTab(tablist, tabs[nextIdx], true, styles);
        }
      });
    });
  });

  document.querySelectorAll('button[aria-expanded][aria-controls]').forEach((btn) => {
    btn.addEventListener("click", () => {
      const expanded = btn.getAttribute("aria-expanded") === "true";
      const next = !expanded;
      btn.setAttribute("aria-expanded", next ? "true" : "false");
      const icon = btn.querySelector(".material-symbols-outlined");
      if (icon) {
        const glyph = icon.textContent.trim();
        if (glyph === "expand_more" || glyph === "chevron_right") {
          icon.textContent = next ? "expand_more" : "chevron_right";
        }
      }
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
    const isDark =
      sw.classList.contains("bg-dark-primary") ||
      sw.classList.contains("bg-dark-switch-off") ||
      document.body.classList.contains("bg-dark-canvas");
    const onTrackClass = isDark ? "bg-dark-primary" : "bg-light-primary";
    const offTrackClass = isDark ? "bg-dark-switch-off" : "bg-light-switch-off";
    const knob = sw.querySelector("span");
    const onKnobClass = isDark ? "bg-dark-on-primary" : "bg-light-on-primary";
    const offKnobClass = isDark ? "bg-dark-surface" : "bg-light-surface";

    sw.addEventListener("click", () => {
      const checked = sw.getAttribute("aria-checked") === "true";
      const next = !checked;
      sw.setAttribute("aria-checked", next ? "true" : "false");
      sw.classList.toggle(onTrackClass, next);
      sw.classList.toggle(offTrackClass, !next);
      sw.classList.toggle("justify-end", next);
      sw.classList.toggle("justify-start", !next);
      if (knob) {
        knob.classList.toggle(onKnobClass, next);
        knob.classList.toggle(offKnobClass, !next);
      }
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
