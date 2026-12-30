package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"html"
	"strings"
)

const (
	systemAppRootID          = "doro-app-root"
	deepViewRootID           = "doro-deepview-root"
	systemAppRootOpenTag     = `<main id="doro-app-root">`
	systemAppRootCloseTag    = `</main>`
	systemAppRootCloseMarker = systemAppRootCloseTag + "\n" + `<script>`
)

// webviewSROnlyCSS returns the shared visually-hidden utility class used by
// Dorothy's embedded WebView shells to provide programmatic labels without
// altering compact inline layouts.
func webviewSROnlyCSS() string {
	return `.sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}`
}

// renderWebViewMainLandmark wraps primary WebView body markup in a semantic
// <main> landmark (WCAG 2.2 SC 1.3.1 / ARIA11) with an optional ID and extra
// HTML attributes.
func renderWebViewMainLandmark(id string, extraAttrs [][2]string, innerHTML string) string {
	var b strings.Builder
	b.Grow(len(innerHTML) + 48)
	b.WriteString(`<main`)
	if id != "" {
		b.WriteString(` id="`)
		b.WriteString(html.EscapeString(id))
		b.WriteByte('"')
	}
	for _, attr := range extraAttrs {
		if attr[0] == "" {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(attr[0])
		b.WriteString(`="`)
		b.WriteString(html.EscapeString(attr[1]))
		b.WriteByte('"')
	}
	b.WriteByte('>')
	b.WriteString(innerHTML)
	b.WriteString(systemAppRootCloseTag)
	return b.String()
}

// renderSystemAppMainRoot wraps system, Kanban, deliverables, and offline
// recovery WebView content inside <main id="doro-app-root">...</main>,
// preserving the #doro-app-root hook for in-place DOM refreshes.
func renderSystemAppMainRoot(innerHTML string) string {
	return renderWebViewMainLandmark(systemAppRootID, nil, innerHTML)
}

// renderWebViewMainRoot wraps fallback side-app WebView content in <main>.
func renderWebViewMainRoot(innerHTML string) string {
	return renderWebViewMainLandmark("", nil, innerHTML)
}

// renderFormLabel emits an explicit <label for="..."> element (WCAG 2.2 H44),
// optionally hidden visually via the shared .sr-only utility class.
func renderFormLabel(forID, text string, srOnly bool) string {
	var b strings.Builder
	b.WriteString(`<label for="`)
	b.WriteString(html.EscapeString(forID))
	b.WriteByte('"')
	if srOnly {
		b.WriteString(` class="sr-only"`)
	}
	b.WriteByte('>')
	b.WriteString(html.EscapeString(text))
	b.WriteString(`</label>`)
	return b.String()
}

// renderSROnlyLabel emits a visually-hidden <label for="..." class="sr-only">
// element for compact inline form rows.
func renderSROnlyLabel(forID, text string) string {
	return renderFormLabel(forID, text, true)
}

// uniqueDOMID builds a deterministic, collision-resistant HTML element ID from
// a prefix and arbitrary identifier by combining the sanitized slug with a short
// stable SHA-256 hex digest of the raw value.
func uniqueDOMID(prefix, raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return prefix + "-" + sanitizeDOMID(raw) + "-" + hex.EncodeToString(sum[:4])
}
