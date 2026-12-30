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
// for WAI-ARIA tablists using roving tabindex and ArrowLeft, ArrowRight, Home,
// and End keyboard navigation (WCAG 2.2 SC 2.1.1, Techniques G202 and G90).
func buildWebViewTablistControllerJS() string {
	return `(function() {
  if (typeof window.__dorothyBindTablistKeyboard === "function") return;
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
      var nextIdx = -1;
      if (ev.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
      else if (ev.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
      else if (ev.key === "Home") nextIdx = 0;
      else if (ev.key === "End") nextIdx = tabs.length - 1;
      if (nextIdx < 0) return;
      ev.preventDefault();
      for (var i = 0; i < tabs.length; i++) {
        var active = i === nextIdx;
        tabs[i].setAttribute("aria-selected", active ? "true" : "false");
        tabs[i].setAttribute("tabindex", active ? "0" : "-1");
      }
      var nextTab = tabs[nextIdx];
      if (typeof nextTab.focus === "function") nextTab.focus();
      if (typeof onActivate === "function") {
        onActivate(nextTab, nextIdx, tabs);
      } else if (typeof nextTab.click === "function") {
        nextTab.click();
      }
    });
  };
})();`
}
