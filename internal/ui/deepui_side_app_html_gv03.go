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
	scriptBody := buildWebViewTablistControllerJS() + "\n" + fmt.Sprintf(deepViewSideAppScriptTemplate, bootJSON, projJSON)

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
  .dv-pill-warn { background: var(--dv-warn-bg); color: var(--dv-warn-fg); }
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
  .dv-btn-primary { background: var(--dv-accent); border-color: var(--dv-accent); color: #fff; }
  .dv-input, .dv-select {
    border: 1px solid var(--dv-line);
    background: var(--dv-bg);
    color: var(--dv-fg);
    border-radius: 8px;
    padding: 6px 9px;
    font: inherit;
    font-size: 12.5px;
  }
  .dv-table-tools { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 8px; }
  .dv-table-tools .dv-input { flex: 1 1 160px; min-width: 120px; }
  table.dv-table { width: 100%%; border-collapse: collapse; font-size: 12.5px; }
  table.dv-table th, table.dv-table td {
    text-align: left;
    padding: 7px 8px;
    border-bottom: 1px solid var(--dv-line);
    font-variant-numeric: tabular-nums;
  }
  table.dv-table th button {
    border: none; background: none; color: var(--dv-muted);
    font: inherit; font-weight: 600; cursor: pointer; padding: 0;
  }
  table.dv-table tr.dv-row-item { cursor: pointer; }
  table.dv-table tr.dv-row-item:hover { background: var(--dv-surface2); }
  table.dv-table tr.dv-row-selected { background: var(--dv-accent-soft); }
  .dv-unknown { color: var(--dv-muted); font-style: italic; }
  .dv-sel-bar {
    display: flex; justify-content: space-between; align-items: center; gap: 8px;
    margin-top: 8px; padding: 7px 10px; border-radius: 8px;
    background: var(--dv-surface2); font-size: 12px;
  }
  .dv-status-note { margin-top: 10px; font-size: 11.5px; color: var(--dv-muted); }
  %s
</style>
</head>
<body>
<div id="doro-deepview-root" data-generated-view-id="%s" data-snapshot-id="%s" data-presentation-rev="%d">%s</div>
<script>
%s
</script>
</body>
</html>`,
		html.EscapeString(proj.Theme),
		html.EscapeString(pageTitle),
		bg, surface, surface2, fg, muted, line, accent, accentSoft, warnBg, warnFg, fontSize,
		buildWebViewFocusVisibleCSS("var(--dv-accent)"),
		html.EscapeString(proj.GeneratedViewID),
		html.EscapeString(proj.SnapshotID),
		proj.PresentationRev,
		ssrBody,
		scriptBody,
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
		for ci, col := range tbl.Columns {
			lbl := col.Label
			if lbl == "" {
				lbl = col.Key
			}
			if tbl.Sortable {
				ariaSort := "none"
				if tbl.SortColumnIndex == ci {
					if tbl.SortAsc {
						ariaSort = "ascending"
					} else {
						ariaSort = "descending"
					}
				}
				fmt.Fprintf(&b, `<th aria-sort="%s">%s</th>`, ariaSort, html.EscapeString(lbl))
			} else {
				fmt.Fprintf(&b, `<th>%s</th>`, html.EscapeString(lbl))
			}
		}
		b.WriteString(`</tr></thead><tbody>`)
		for ri, row := range tbl.VisibleRows {
			cls := "dv-row-item"
			if row.Selected {
				cls = "dv-row-item dv-row-selected"
			}
			rowKey := row.RowID
			if rowKey == "" {
				rowKey = fmt.Sprintf("%d", ri)
			}
			fmt.Fprintf(&b, `<tr class="%s" tabindex="0" aria-selected="%t" data-dv-key="table-row:%s:%s" data-row-id="%s" data-selected="%t">`,
				cls, row.Selected, html.EscapeString(tbl.TableKey), html.EscapeString(rowKey), html.EscapeString(row.RowID), row.Selected)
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
