package ui

import (
	"fmt"
	"strings"
)

// buildWebViewFocusVisibleCSS returns a shared, offline-safe :focus-visible
// CSS block for embedded Dorothy WebViews (WCAG 2.2 SC 2.4.7, Techniques C45
// and G195). outlineColor may be a CSS custom property (e.g. var(--doro-primary))
// or a theme-resolved hex color.
func buildWebViewFocusVisibleCSS(outlineColor string) string {
	color := strings.TrimSpace(outlineColor)
	if color == "" {
		color = "#A83862"
	}
	return fmt.Sprintf(
		`a:focus-visible, button:focus-visible, input:focus-visible, select:focus-visible, textarea:focus-visible, [role="tab"]:focus-visible, [role="switch"]:focus-visible, [tabindex]:focus-visible { outline: 2px solid %s; outline-offset: 2px; }`,
		color,
	)
}

// buildWebViewTablistControllerJS returns a self-contained inline JavaScript
// helper that registers window.__dorothyBindTablistKeyboard(root, tabSelector, onActivate)
// and window.__dorothySyncTablistRovingTabindex(tab) for WAI-ARIA tablists using
// manual activation: ArrowLeft, ArrowRight, Home, and End move roving tabindex
// and focus without mutating aria-selected, while Enter and Space invoke
// onActivate (or tab.click()) so selection state stays in sync with host/local
// panel activation (WCAG 2.2 SC 2.1.1, Techniques G202 and G90).
func buildWebViewTablistControllerJS() string {
	return `(function() {
  if (typeof window.__dorothyBindTablistKeyboard === "function") return;
  function syncTablistRovingTabindex(tab) {
    if (!tab || !tab.getAttribute || tab.getAttribute("role") !== "tab") return;
    if (tab.disabled || tab.getAttribute("aria-disabled") === "true") return;
    var list = typeof tab.closest === "function" ? tab.closest('[role="tablist"]') : null;
    if (!list || typeof list.querySelectorAll !== "function") return;
    var rawTabs = list.querySelectorAll('[role="tab"]');
    for (var i = 0; i < rawTabs.length; i++) {
      rawTabs[i].setAttribute("tabindex", rawTabs[i] === tab ? "0" : "-1");
    }
  }
  window.__dorothySyncTablistRovingTabindex = syncTablistRovingTabindex;
  window.__dorothyBindTablistKeyboard = function(root, tabSelector, onActivate) {
    var targetRoot = root || document;
    var selector = tabSelector || '[role="tab"]';
    if (!targetRoot || typeof targetRoot.addEventListener !== "function") return;
    targetRoot.addEventListener("keydown", function(ev) {
      if (!ev || ev.ctrlKey || ev.metaKey || ev.altKey) return;
      var target = ev.target;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.tagName === "SELECT" || target.isContentEditable)) {
        return;
      }
      var tab = target && target.closest ? target.closest(selector) : null;
      if (!tab) return;
      var list = tab.closest('[role="tablist"]');
      if (!list) return;
      var rawTabs = Array.prototype.slice.call(list.querySelectorAll('[role="tab"]'));
      var tabs = rawTabs.filter(function(el) {
        return !el.disabled && el.getAttribute("aria-disabled") !== "true";
      });
      var idx = tabs.indexOf(tab);
      if (idx < 0 || tabs.length === 0) return;
      if (ev.key === "Enter" || ev.key === " " || ev.key === "Spacebar") {
        ev.preventDefault();
        if (typeof onActivate === "function") {
          onActivate(tab, idx, tabs);
        } else if (typeof tab.click === "function") {
          tab.click();
        }
        return;
      }
      var nextIdx = -1;
      if (ev.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
      else if (ev.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
      else if (ev.key === "Home") nextIdx = 0;
      else if (ev.key === "End") nextIdx = tabs.length - 1;
      if (nextIdx < 0) return;
      ev.preventDefault();
      var nextTab = tabs[nextIdx];
      syncTablistRovingTabindex(nextTab);
      if (typeof nextTab.focus === "function") nextTab.focus();
    });
  };
})();`
}
