package ui

import (
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"

	"dorothy/internal/model"
)

// buildSystemAppThemeVars builds only the :root CSS custom property declarations
// from Stage A's paletteFor(dark) and trust/offline token helpers so both <head>
// initial render and in-place #doro-app-root updates stay in 1:1 parity.
func buildSystemAppThemeVars(dark bool, fontSize int, fontFamily string) string {
	p := paletteFor(dark)
	sysTok := trustDomainTokensForPalette(TrustDomainSystem, p)
	mcpTok := trustDomainTokensForPalette(TrustDomainMCP, p)
	sbxTok := trustDomainTokensForPalette(TrustDomainExternalSandbox, p)
	selTok := selectionAccentTokensForPalette(p)
	offTok := offlineResilienceTokensForPalette(p)
	swOffTrack, swKnob := uiSwitchPillColors(false, false, p)
	swOnTrack, _ := uiSwitchPillColors(true, false, p)

	fs := model.ClampFontSize(fontSize)
	if fs <= 0 {
		fs = model.DefaultFontSize
	}
	fontStack := resolveChatFontStack(fontFamily)

	return fmt.Sprintf(`:root {
  --doro-canvas: %s;
  --doro-surface: %s;
  --doro-surface-alt: %s;
  --doro-line: %s;
  --doro-line-strong: %s;
  --doro-text: %s;
  --doro-text-muted: %s;
  --doro-text-subtle: %s;
  --doro-primary: %s;
  --doro-primary-hover: %s;
  --doro-on-primary: %s;
  --doro-soft-accent: %s;
  --doro-on-soft-accent: %s;
  --doro-success: %s;
  --doro-on-success: %s;
  --doro-success-soft: %s;
  --doro-warning: %s;
  --doro-warning-soft: %s;
  --doro-warning-banner: %s;
  --doro-warning-line: %s;
  --doro-danger: %s;
  --doro-danger-soft: %s;
  --doro-trust-system-fg: %s;
  --doro-trust-system-bg: %s;
  --doro-trust-mcp-fg: %s;
  --doro-trust-mcp-bg: %s;
  --doro-trust-sandbox-fg: %s;
  --doro-trust-sandbox-bg: %s;
  --doro-trust-sandbox-line: %s;
  --doro-trust-sandbox-banner: %s;
  --doro-selection-bar: %s;
  --doro-offline-fg: %s;
  --doro-offline-banner: %s;
  --doro-offline-line: %s;
  --doro-offline-chip: %s;
  --doro-switch-on: %s;
  --doro-switch-off: %s;
  --doro-switch-knob: %s;
  --doro-font-size: %dpx;
  --doro-font-ui: %s;
  --doro-font-display: %s;
  --doro-font-mono: %s;
}`,
		colorToCSS(p.Canvas),
		colorToCSS(p.Surface),
		colorToCSS(p.Surface2),
		colorToCSS(p.Line),
		colorToCSS(p.LineStrong),
		colorToCSS(p.Text),
		colorToCSS(p.Text2),
		colorToCSS(p.Text3),
		colorToCSS(p.Accent),
		colorToCSS(p.AccentHover),
		colorToCSS(p.OnAccent),
		colorToCSS(p.AccentSoft),
		colorToCSS(p.OnAccentSoft),
		colorToCSS(p.Success),
		colorToCSS(p.OnSuccess),
		colorToCSS(p.SuccessSoft),
		colorToCSS(p.Warning),
		colorToCSS(p.WarningSoft),
		colorToCSS(p.WarningBanner),
		colorToCSS(p.WarningLine),
		colorToCSS(p.Danger),
		colorToCSS(p.DangerSoft),
		colorToCSS(sysTok.Foreground),
		colorToCSS(sysTok.Background),
		colorToCSS(mcpTok.Foreground),
		colorToCSS(mcpTok.Background),
		colorToCSS(sbxTok.Foreground),
		colorToCSS(sbxTok.Background),
		colorToCSS(sbxTok.Border),
		colorToCSS(sbxTok.BannerBg),
		colorToCSS(selTok.BarColor),
		colorToCSS(offTok.Text),
		colorToCSS(offTok.BannerBg),
		colorToCSS(offTok.BannerBorder),
		colorToCSS(offTok.ChipBg),
		colorToCSS(swOnTrack),
		colorToCSS(swOffTrack),
		colorToCSS(swKnob),
		fs,
		fontStack,
		fontDisplay,
		fontMono,
	)
}

// buildSystemAppBaseStyles builds the theme-agnostic CSS rules consuming
// --doro-* custom properties so in-place appearance updates only need to swap
// #doro-theme-vars.
func buildSystemAppBaseStyles() string {
	return fmt.Sprintf(`* { box-sizing: border-box; }
[hidden], [role="tabpanel"][hidden] { display: none !important; }
body {
  margin: 0;
  padding: 20px 24px;
  background: var(--doro-canvas);
  color: var(--doro-text);
  font-family: var(--doro-font-ui);
  font-size: var(--doro-font-size);
  line-height: 1.55;
  font-variant-numeric: tabular-nums;
}
h1, h2, h3 { margin: 0; font-weight: 600; color: var(--doro-text); }
.page-header { display: flex; justify-content: space-between; align-items: flex-end; gap: 12px; flex-wrap: wrap; margin-bottom: 14px; }
.page-kicker { font-size: 12px; font-weight: 500; color: var(--doro-trust-system-fg); margin-bottom: 4px; display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.page-title { font-family: var(--doro-font-display); font-size: 26px; line-height: 1.25; letter-spacing: -0.2px; }
.page-sub, .muted { color: var(--doro-text-muted); font-size: 12.5px; margin: 4px 0 0 0; }
.subtle { color: var(--doro-text-subtle); font-size: 12px; }
h2 { font-size: 13.5px; margin: 18px 0 8px 0; color: var(--doro-text); display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.card {
  background: var(--doro-surface);
  border: 1px solid var(--doro-line);
  border-radius: 12px;
  padding: 14px 16px;
  margin-bottom: 12px;
}
.card-highlighted {
  background: var(--doro-surface);
  border: 1px solid var(--doro-primary);
  border-left: 3px solid var(--doro-selection-bar);
  border-radius: 12px;
  padding: 14px 16px;
  margin-bottom: 12px;
}
.card-candidate {
  background: var(--doro-soft-accent);
  border: 1px solid var(--doro-primary);
  border-radius: 12px;
  padding: 14px 16px;
  margin-bottom: 12px;
}
.row { display: flex; justify-content: space-between; align-items: center; gap: 10px; padding: 5px 0; flex-wrap: wrap; }
.row-divider { border-top: 1px solid var(--doro-line); padding-top: 8px; margin-top: 8px; }
.stack { display: flex; flex-direction: column; gap: 8px; }
.inline-group { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.badge, .badge-primary {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 9px; border-radius: 9999px;
  background: var(--doro-soft-accent); color: var(--doro-on-soft-accent);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.badge-trust-system {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 9px; border-radius: 9999px;
  background: var(--doro-trust-system-bg); color: var(--doro-trust-system-fg);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.badge-trust-mcp {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 9px; border-radius: 9999px;
  background: var(--doro-trust-mcp-bg); color: var(--doro-trust-mcp-fg);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.badge-trust-sandbox, .badge-amber {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 9px; border-radius: 9999px;
  background: var(--doro-trust-sandbox-bg); color: var(--doro-trust-sandbox-fg);
  border: 1px solid var(--doro-trust-sandbox-line);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.badge-muted {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 8px; border-radius: 9999px;
  background: var(--doro-surface-alt); color: var(--doro-text-muted);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.badge-danger {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 2px 8px; border-radius: 9999px;
  background: var(--doro-danger-soft); color: var(--doro-danger);
  font-size: 11.5px; font-weight: 500; white-space: nowrap;
}
.warn, .amber-banner {
  background: var(--doro-offline-banner);
  color: var(--doro-offline-fg);
  border: 1px solid var(--doro-offline-line);
  border-radius: 12px;
  padding: 12px 14px;
  margin-bottom: 12px;
  font-size: 12.5px;
}
.status-banner {
  display: none;
  border-radius: 10px;
  padding: 9px 12px;
  margin-bottom: 12px;
  font-size: 12.5px;
  border: 1px solid var(--doro-line);
  background: var(--doro-surface);
  color: var(--doro-text);
}
.status-banner.visible { display: block; }
code {
  font-family: var(--doro-font-mono);
  font-size: 12px;
  background: var(--doro-surface-alt);
  color: var(--doro-text);
  padding: 1px 6px;
  border-radius: 6px;
}
.quote {
  border-left: 3px solid var(--doro-selection-bar);
  padding: 6px 10px;
  margin: 8px 0;
  background: var(--doro-canvas);
  border-radius: 0 8px 8px 0;
  color: var(--doro-text-muted);
  font-size: 12.5px;
}
.seg-tabs {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 3px;
  border-radius: 10px;
  background: var(--doro-surface-alt);
  margin-bottom: 14px;
  flex-wrap: wrap;
}
.seg-tab {
  border: 1px solid transparent;
  background: transparent;
  color: var(--doro-text-muted);
  padding: 5px 12px;
  border-radius: 7px;
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
}
.seg-tab[aria-selected="true"] {
  background: var(--doro-surface);
  color: var(--doro-text);
  border-color: var(--doro-line);
}
.seg-tab:focus-visible, button:focus-visible, input:focus-visible, select:focus-visible, textarea:focus-visible {
  outline: 2px solid var(--doro-primary);
  outline-offset: 2px;
}
input, select, textarea {
  background: var(--doro-canvas);
  color: var(--doro-text);
  border: 1px solid var(--doro-line-strong);
  border-radius: 8px;
  padding: 6px 10px;
  font: inherit;
  font-size: 12.5px;
}
button {
  cursor: pointer;
  border-radius: 8px;
  border: 1px solid var(--doro-line-strong);
  background: var(--doro-surface);
  color: var(--doro-text);
  padding: 6px 12px;
  font-size: 12.5px;
  font-weight: 500;
  transition: background-color 120ms ease-out, border-color 120ms ease-out, opacity 120ms ease-out;
}
button:hover:not(:disabled) { background: var(--doro-surface-alt); }
button.primary {
  background: var(--doro-primary);
  color: var(--doro-on-primary);
  border-color: transparent;
}
button.primary:hover:not(:disabled) { background: var(--doro-primary-hover); }
button:disabled, button[aria-disabled="true"] { opacity: 0.55; cursor: not-allowed; }
.actions { display: flex; gap: 8px; flex-wrap: wrap; margin-top: 8px; align-items: center; }

/* Unified 34x20 keyboard-focusable white-dot switch pill (DESIGN.md uiSwitchPill) */
.switch-pair { display: inline-flex; align-items: center; gap: 6px; }
.switch-label { font-size: 12px; color: var(--doro-text-muted); cursor: pointer; white-space: nowrap; }
.doro-switch {
  width: %dpx;
  height: %dpx;
  padding: %dpx;
  border-radius: 9999px;
  border: none;
  background: var(--doro-switch-off);
  display: inline-flex;
  align-items: center;
  justify-content: flex-start;
  flex-shrink: 0;
  cursor: pointer;
  transition: background-color 120ms ease-out;
}
.doro-switch[aria-checked="true"] {
  background: var(--doro-switch-on);
  justify-content: flex-end;
}
.doro-switch-thumb {
  width: %dpx;
  height: %dpx;
  border-radius: 9999px;
  background: var(--doro-switch-knob);
  display: block;
  pointer-events: none;
}

/* Summary Spine & 2x2 Offline Guard Grid */
.spine-track { display: flex; align-items: stretch; gap: 8px; flex-wrap: wrap; margin-top: 8px; }
.spine-node {
  flex: 1 1 160px;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--doro-canvas);
  border: 1px solid var(--doro-line);
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.spine-node-active {
  background: var(--doro-soft-accent);
  border-color: var(--doro-primary);
  color: var(--doro-on-soft-accent);
}
.spine-arrow { display: flex; align-items: center; color: var(--doro-text-subtle); font-size: 14px; }
.guard-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 10px; margin-top: 8px; }
.guard-tile {
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--doro-canvas);
  border: 1px solid var(--doro-line);
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.guard-dot { width: 8px; height: 8px; border-radius: 9999px; display: inline-block; flex-shrink: 0; }
.dot-success { background: var(--doro-success); }
.dot-warning { background: var(--doro-warning); }
.dot-danger { background: var(--doro-danger); }
.dot-muted { background: var(--doro-text-subtle); }
.danger-banner {
  background: var(--doro-danger-soft);
  color: var(--doro-danger);
  border: 1px solid var(--doro-danger);
  border-radius: 12px;
  padding: 12px 14px;
  margin-bottom: 12px;
  font-size: 12.5px;
}
.harness-group {
  border: 1px solid var(--doro-line);
  border-radius: 10px;
  overflow: hidden;
  margin-bottom: 10px;
}
.harness-header {
  padding: 8px 12px;
  background: var(--doro-surface-alt);
  border-bottom: 1px solid var(--doro-line);
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.model-row {
  padding: 8px 12px;
  background: var(--doro-surface);
  border-top: 1px solid var(--doro-line);
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  flex-wrap: nowrap;
}
.model-row:first-child { border-top: none; }
.model-row-active {
  background: var(--doro-soft-accent);
  border-left: 3px solid var(--doro-selection-bar);
}
.model-info {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  flex: 1 1 auto;
}
.model-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 100%%;
}
.model-controls {
  display: flex;
  align-items: center;
  gap: 14px;
  flex-shrink: 0;
}
@media (max-width: 520px) {
  .model-row { flex-wrap: wrap; }
}
.uninstalled-harnesses {
  margin-top: 10px;
  border: 1px dashed var(--doro-line-strong);
  border-radius: 10px;
  padding: 8px 12px;
  background: var(--doro-canvas);
}
.uninstalled-summary {
  cursor: pointer;
  font-size: 12.5px;
  font-weight: 500;
  color: var(--doro-text-muted);
  user-select: none;
}
.uninstalled-body {
  margin-top: 10px;
}
.diff-removed {
  background: var(--doro-danger-soft);
  color: var(--doro-danger);
  text-decoration: line-through;
  padding: 4px 10px;
  border-radius: 6px;
}
.diff-added {
  background: var(--doro-success-soft);
  color: var(--doro-success);
  padding: 4px 10px;
  border-radius: 6px;
}
.diff-context {
  padding: 2px 10px;
  color: var(--doro-text-muted);
}`,
		SwitchPillWidth,
		SwitchPillHeight,
		SwitchKnobInset,
		SwitchKnobSize,
		SwitchKnobSize,
	)
}

func buildSystemAppStyles(dark bool, fontSize int, fontFamily string) string {
	return buildSystemAppThemeVars(dark, fontSize, fontFamily) + "\n" + buildSystemAppBaseStyles()
}

func sanitizeDOMID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "item"
	}
	return res
}

type switchHTMLOptions struct {
	ID              string
	Checked         bool
	Disabled        bool
	AriaLabel       string
	AriaLabelledBy  string
	SwitchAction    string
	SwitchOnAction  string
	SwitchOffAction string
	SwitchField     string
	TargetID        string
	HarnessID       string
	ModelID         string
	ExpectedVersion int64
}

// renderAccessibleSwitchHTML emits a native keyboard-focusable white-dot switch
// (<button type="button" role="switch" aria-checked="...">) matching DESIGN.md
// and PR #91's accessibility specification.
func renderAccessibleSwitchHTML(b *strings.Builder, opts switchHTMLOptions) {
	b.WriteString(`<button type="button" role="switch" class="doro-switch"`)
	if opts.ID != "" {
		fmt.Fprintf(b, ` id="%s"`, html.EscapeString(opts.ID))
	}
	if opts.Checked {
		b.WriteString(` aria-checked="true"`)
	} else {
		b.WriteString(` aria-checked="false"`)
	}
	if opts.AriaLabelledBy != "" {
		fmt.Fprintf(b, ` aria-labelledby="%s"`, html.EscapeString(opts.AriaLabelledBy))
	} else if opts.AriaLabel != "" {
		fmt.Fprintf(b, ` aria-label="%s"`, html.EscapeString(opts.AriaLabel))
	}
	if opts.SwitchAction != "" {
		fmt.Fprintf(b, ` data-doro-switch-action="%s"`, html.EscapeString(opts.SwitchAction))
	}
	if opts.SwitchOnAction != "" {
		fmt.Fprintf(b, ` data-doro-switch-on="%s"`, html.EscapeString(opts.SwitchOnAction))
	}
	if opts.SwitchOffAction != "" {
		fmt.Fprintf(b, ` data-doro-switch-off="%s"`, html.EscapeString(opts.SwitchOffAction))
	}
	if opts.SwitchField != "" {
		fmt.Fprintf(b, ` data-doro-switch-field="%s"`, html.EscapeString(opts.SwitchField))
	}
	if opts.TargetID != "" {
		fmt.Fprintf(b, ` data-doro-target="%s"`, html.EscapeString(opts.TargetID))
	}
	if opts.HarnessID != "" {
		fmt.Fprintf(b, ` data-doro-harness="%s"`, html.EscapeString(opts.HarnessID))
	}
	if opts.ModelID != "" {
		fmt.Fprintf(b, ` data-doro-model="%s"`, html.EscapeString(opts.ModelID))
	}
	if opts.ExpectedVersion > 0 {
		fmt.Fprintf(b, ` data-doro-expected-version="%d"`, opts.ExpectedVersion)
	}
	if opts.Disabled {
		b.WriteString(` disabled aria-disabled="true"`)
	}
	b.WriteString(`><span class="doro-switch-thumb" aria-hidden="true"></span></button>`)
}

// isSystemOfflineModelFree reports whether the Settings / Life-Loop view should
// display Screen 08's calm warm-amber offline model-free recovery section.
func isSystemOfflineModelFree(proj SystemAppProjection) bool {
	if proj.Base.CoreOffline {
		return true
	}
	if proj.ConfigView != nil {
		if !proj.ConfigView.ModelAvailable || proj.ConfigView.Standalone || strings.TrimSpace(proj.ConfigView.WaitingReason) != "" {
			return true
		}
		if proj.ConfigView.Actual != nil {
			switch proj.ConfigView.Actual.VerificationStatus {
			case model.VerifyStatusPolicyBlocked, model.VerifyStatusMismatch:
				return true
			}
		}
	}
	if !proj.Base.AgentConnected && strings.TrimSpace(proj.Base.Model) == "" && len(proj.Harnesses) > 0 {
		return true
	}
	return false
}

// renderOfflineRecoverySection renders Screen 08's calm warm-amber offline
// model-free recovery banner when Core is running without models, or an honest
// Core-unreachable diagnostic alert when proj.Base.CoreOffline is true.
func renderOfflineRecoverySection(b *strings.Builder, proj SystemAppProjection, ver int64, savedHarness, waitingReason string) {
	if !isSystemOfflineModelFree(proj) {
		return
	}
	if proj.Base.CoreOffline {
		reasonText := strings.TrimSpace(waitingReason)
		if reasonText == "" {
			reasonText = "与本地 Core 守护进程的连接已断开，当前仅展示缓存状态。定时提醒、持久反射及配置写入需等待 Core 重连后恢复。"
		}
		b.WriteString(`<section class="danger-banner" data-section="offline-recovery" data-core-offline="true" data-core-reachable="false" role="alert">`)
		b.WriteString(`<div class="row">`)
		b.WriteString(`<div class="inline-group"><span class="guard-dot dot-danger" aria-hidden="true"></span><strong>Core 暂不可达 · 本地只读诊断</strong></div>`)
		b.WriteString(`<span class="badge-danger">Core 连接已断开 · 待重连</span>`)
		b.WriteString(`</div>`)
		fmt.Fprintf(b, `<p style="margin:6px 0 10px 0">%s</p>`, html.EscapeString(reasonText))
		b.WriteString(`<div class="card" style="margin:8px 0 0 0" data-section="offline-core-guards">`)
		b.WriteString(`<div class="row"><strong>Core 能力状态（当前未连通）</strong><span class="badge-danger">等待 Core 重连后核实</span></div>`)
		b.WriteString(`<div class="guard-grid">`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>定时提醒调度</strong></div><span class="subtle">Core 未连接 · 无法核实实时调度</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>持久反射规则</strong></div><span class="subtle">Core 未连接 · 无法核实实时运行态</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>按段历史落盘</strong></div><span class="subtle">本地只读缓存可见 · 写操作需等待重连</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-warning" aria-hidden="true"></span><strong>离线诊断指引</strong></div><span class="subtle">可运行 <code>doro status</code> 检查并重启本地 Core</span></div>`)
		b.WriteString(`</div></div></section>`)
		return
	}
	reasonText := strings.TrimSpace(waitingReason)
	if reasonText == "" {
		reasonText = "当前无可用推理模型。定时提醒、确定性反射与本地设置仍照常运行；你的留言会安全落盘，恢复后自动续接。"
	}
	pendingQueue := proj.Base.PendingQueue
	activeReminders := proj.Base.ActiveReminder
	if activeReminders == 0 && len(proj.Reminders) > 0 {
		for _, r := range proj.Reminders {
			if r.Status == model.ReminderActive {
				activeReminders++
			}
		}
	}
	activeReflexes := 0
	for _, r := range proj.ReflexRules {
		if r.Status == model.ReflexRuleEnabled {
			activeReflexes++
		}
	}

	b.WriteString(`<section class="amber-banner" data-section="offline-recovery" data-offline-lifeloop="true" data-core-reachable="true" role="status">`)
	b.WriteString(`<div class="row">`)
	b.WriteString(`<div class="inline-group"><span class="guard-dot dot-warning" aria-hidden="true"></span><strong>Core 运行中 · 暂无可用模型（离线生命循环恢复）</strong></div>`)
	fmt.Fprintf(b, `<span class="badge-amber">已安全落盘 · 待处理留言 (%d) · 保留原话</span>`, pendingQueue)
	b.WriteString(`</div>`)
	fmt.Fprintf(b, `<p style="margin:6px 0 10px 0">%s</p>`, html.EscapeString(reasonText))

	// Render per-harness recovery actions: re-probe broken/unauthenticated harnesses,
	// and one-click switch to any ready alternative harness.
	for _, h := range proj.Harnesses {
		isCurrent := strings.EqualFold(h.ID, savedHarness)
		switch h.Availability {
		case model.AvailabilityAvailable:
			if !isCurrent {
				switchModel, allowed, blockedReason := selectRecoveryModel(h)
				if !allowed {
					fmt.Fprintf(b, `<div class="card" style="margin:8px 0" data-recovery-harness="%s" data-recovery-blocked="policy">
  <div class="row">
    <div><strong>%s</strong> <span class="badge-amber">无可用授权模型</span><div class="subtle">%s</div></div>
    <button type="button" disabled aria-disabled="true" data-recovery-blocked="policy" title="%s">切换主线至 %s（策略已禁用全部模型）</button>
  </div>
</div>`,
						html.EscapeString(h.ID),
						html.EscapeString(h.Name),
						html.EscapeString(blockedReason),
						html.EscapeString(blockedReason),
						html.EscapeString(h.Name),
					)
					continue
				}
				payload := map[string]any{"harness": h.ID}
				if switchModel != "" {
					payload["model"] = switchModel
				}
				paramsJSON, _ := json.Marshal(payload)
				modelNote := ""
				if switchModel != "" {
					modelNote = fmt.Sprintf(` · 推荐模型 <code title="%s">%s</code>`, html.EscapeString(switchModel), html.EscapeString(formatFriendlyModelID(switchModel)))
				}
				fmt.Fprintf(b, `<div class="card" style="margin:8px 0" data-recovery-harness="%s">
  <div class="row">
    <div><strong>%s</strong> <span class="badge-trust-system">可立即接管主线</span><div class="subtle">本地 CLI 已就绪 · %d 个模型%s</div></div>
    <button type="button" class="primary" data-doro-action="config.set" data-doro-expected-version="%d" data-doro-params='%s'>切换主线至 %s 并处理待办 (%d)</button>
  </div>
</div>`,
					html.EscapeString(h.ID),
					html.EscapeString(h.Name),
					len(h.Models),
					modelNote,
					ver,
					html.EscapeString(string(paramsJSON)),
					html.EscapeString(h.Name),
					pendingQueue,
				)
			}
		case model.AvailabilityUnauthenticated, model.AvailabilityUnreachable, model.AvailabilityQuotaExhausted, model.AvailabilityNotInstalled, model.AvailabilityPolicyBlocked:
			reason := strings.TrimSpace(h.AvailabilityReason)
			if reason == "" {
				reason = string(h.Availability)
			}
			fmt.Fprintf(b, `<div class="card" style="margin:8px 0" data-recovery-harness="%s">
  <div class="row">
    <div><strong>%s</strong> <span class="badge-amber">%s</span><div class="subtle">%s</div></div>
    <button type="button" data-doro-action="harness.probe" data-doro-target="%s">重新探测登录态</button>
  </div>
</div>`,
				html.EscapeString(h.ID),
				html.EscapeString(h.Name),
				html.EscapeString(string(h.Availability)),
				html.EscapeString(reason),
				html.EscapeString(h.ID),
			)
		}
	}

	// 2x2 Core Life Loop Capabilities Guard Grid (Screen 08 Card 2)
	b.WriteString(`<div class="card" style="margin:10px 0 0 0" data-section="offline-core-guards">`)
	b.WriteString(`<div class="row"><strong>无模型期间仍在守护的 Core 能力</strong><span class="badge-trust-system">4 项核心能力均在线</span></div>`)
	b.WriteString(`<div class="guard-grid">`)
	fmt.Fprintf(b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>定时提醒调度</strong></div><span class="subtle">正常运行 · 活跃提醒 %d 条</span></div>`, activeReminders)
	fmt.Fprintf(b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>持久反射规则</strong></div><span class="subtle">%d 条运行中 · 免模型执行</span></div>`, activeReflexes)
	fmt.Fprintf(b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>按段历史落盘</strong></div><span class="subtle">只读归档完好 · 排队留言 %d 条已持久化</span></div>`, pendingQueue)
	b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>本地系统 App</strong></div><span class="subtle">记忆、反射与设置均支持离线查阅与修复</span></div>`)
	b.WriteString(`</div>`)
	fmt.Fprintf(b, `<p class="subtle" style="margin:8px 0 0 0">恢复策略说明：切换主线底座时，Core 会先通过检查点封存上一段对话（零数据丢失），再同步交接摘要并续接处理排队中的 %d 条主人留言；已触发的提醒不会重复播报。</p>`, pendingQueue)
	b.WriteString(`</div>`)
	b.WriteString(`</section>`)
}

// selectRecoveryModel picks a strictly policy-allowed model ID for one-click
// offline harness recovery. It NEVER falls back to a policy-forbidden model.
func selectRecoveryModel(h model.HarnessSummaryView) (modelID string, allowed bool, blockedReason string) {
	if len(h.Models) > 0 {
		for _, m := range h.Models {
			if m.AllowUse && strings.TrimSpace(m.ModelID) != "" {
				return m.ModelID, true, ""
			}
		}
		return "", false, "当前模型权限策略已禁止此底座的全部模型，请先在下方开启至少一个「允许使用」后再切换。"
	}
	if h.Policy.Mode == model.PolicyModeAllowlist {
		return "", false, "当前底座处于白名单模式且尚未授权任何可用模型，请先探测并开启至少一个「允许使用」后再切换。"
	}
	return "", true, ""
}

// formatFriendlyModelID turns raw encoded ACP/provider model IDs such as
// "m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking"
// into concise, single-line human-friendly labels like "deepseek-v4.1-flash · thinking".
func formatFriendlyModelID(rawID string) string {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return ""
	}
	decoded := unescapeModelSlug(id)
	_, slugModel, variant := parseStructuredModelID(decoded)
	name := slugModel
	if name == "" {
		name = decoded
	}
	if variant == "" {
		if idx := strings.LastIndex(name, ":v:"); idx >= 0 {
			variant = strings.TrimSpace(name[idx+3:])
			name = strings.TrimSpace(name[:idx])
		}
	}
	if idx := strings.LastIndex(name, "~"); idx >= 0 && idx+1 < len(name) {
		name = strings.TrimSpace(name[idx+1:])
	}
	if idx := strings.LastIndex(name, "/"); idx >= 0 && idx+1 < len(name) {
		name = strings.TrimSpace(name[idx+1:])
	}
	if name == "" {
		name = decoded
	}
	if variant != "" && !strings.EqualFold(variant, "default") {
		return name + " · " + variant
	}
	return name
}

func isUninstalledHarness(h model.HarnessSummaryView, savedHarness string) bool {
	if strings.EqualFold(strings.TrimSpace(h.ID), strings.TrimSpace(savedHarness)) {
		return false
	}
	if h.Availability == model.AvailabilityNotInstalled {
		return true
	}
	if !h.Installed && (h.Availability == "" || h.Availability == model.AvailabilityUnknown) && len(h.Models) == 0 {
		return true
	}
	return false
}

type indexedHarnessView struct {
	idx int
	h   model.HarnessSummaryView
}

func renderSingleHarnessGroup(b *strings.Builder, hi int, h model.HarnessSummaryView, ver int64, savedHarness, savedModel string) {
	dotClass := "dot-muted"
	if h.Availability == model.AvailabilityAvailable {
		dotClass = "dot-success"
	} else if h.Availability == model.AvailabilityUnauthenticated || h.Availability == model.AvailabilityQuotaExhausted || h.Availability == model.AvailabilityUnreachable {
		dotClass = "dot-warning"
	}
	fmt.Fprintf(b, `<div class="harness-group" data-harness-id="%s">
  <div class="harness-header">
    <div class="inline-group">
      <span class="guard-dot %s" aria-hidden="true"></span>
      <strong>%s</strong>
      <code>%s</code>
      <span class="badge-muted">%s · %s</span>
      <span class="subtle">%d 个模型</span>
    </div>
    <button type="button" data-doro-action="harness.probe" data-doro-target="%s">重新探测</button>
  </div>`,
		html.EscapeString(h.ID),
		dotClass,
		html.EscapeString(h.Name),
		html.EscapeString(h.ID),
		html.EscapeString(string(h.Availability)),
		html.EscapeString(string(h.Policy.Mode)),
		len(h.Models),
		html.EscapeString(h.ID),
	)

	if len(h.Models) == 0 {
		reason := strings.TrimSpace(h.AvailabilityReason)
		if reason == "" {
			reason = "尚未探测到模型目录，可点击「重新探测」刷新。"
		}
		fmt.Fprintf(b, `<div class="model-row"><span class="subtle">%s</span></div>`, html.EscapeString(reason))
	} else {
		for mi, m := range h.Models {
			slug := fmt.Sprintf("%s-%d-%s-%d", sanitizeDOMID(h.ID), hi, sanitizeDOMID(m.ModelID), mi)
			modelDOMID := "model-" + slug
			lblUseID := "lbl-" + slug + "-use"
			swUseID := "sw-" + slug + "-use"
			lblAutoID := "lbl-" + slug + "-auto"
			swAutoID := "sw-" + slug + "-auto"

			isDefault := strings.EqualFold(h.ID, savedHarness) && m.ModelID == savedModel
			rowClass := "model-row"
			if isDefault {
				rowClass = "model-row model-row-active"
			}
			stateBadge := `<span class="badge-muted">仅手动选择</span>`
			if !m.AllowUse {
				stateBadge = `<span class="badge-danger">已禁止使用</span>`
			} else if isDefault {
				stateBadge = `<span class="badge-trust-system">主线默认</span>`
			} else if m.AllowAutonomous {
				stateBadge = `<span class="badge-primary">允许自主</span>`
			}

			friendlyName := formatFriendlyModelID(m.ModelID)
			fmt.Fprintf(b, `<div class="%s" data-model-id="%s">
    <div class="model-info">
      <code id="%s" class="model-name" title="%s">%s</code>
      %s
    </div>
    <div class="model-controls">
      <div class="switch-pair">
        <label id="%s" for="%s" class="switch-label">允许使用</label>`,
				rowClass,
				html.EscapeString(m.ModelID),
				html.EscapeString(modelDOMID),
				html.EscapeString(m.ModelID),
				html.EscapeString(friendlyName),
				stateBadge,
				html.EscapeString(lblUseID),
				html.EscapeString(swUseID),
			)
			renderAccessibleSwitchHTML(b, switchHTMLOptions{
				ID:              swUseID,
				Checked:         m.AllowUse,
				AriaLabelledBy:  modelDOMID + " " + lblUseID,
				SwitchAction:    string(model.ActionModelPolicySet),
				SwitchField:     "allow_use",
				HarnessID:       h.ID,
				ModelID:         m.ModelID,
				ExpectedVersion: ver,
			})
			fmt.Fprintf(b, `</div>
      <div class="switch-pair">
        <label id="%s" for="%s" class="switch-label">允许自主调用</label>`,
				html.EscapeString(lblAutoID),
				html.EscapeString(swAutoID),
			)
			renderAccessibleSwitchHTML(b, switchHTMLOptions{
				ID:              swAutoID,
				Checked:         m.AllowAutonomous,
				Disabled:        !m.AllowUse,
				AriaLabelledBy:  modelDOMID + " " + lblAutoID,
				SwitchAction:    string(model.ActionModelPolicySet),
				SwitchField:     "allow_autonomous",
				HarnessID:       h.ID,
				ModelID:         m.ModelID,
				ExpectedVersion: ver,
			})
			b.WriteString(`</div></div></div>`)
		}
	}
	b.WriteString(`</div>`)
}

// renderHarnessModelPolicySection renders Screen 07's per-harness model catalog
// with accessible white-dot dual switches ("允许使用" / "允许自主调用") bound to
// ActionModelPolicySet and harness re-probe controls. Uninstalled CLIs are
// collapsed by default inside a <details> section so active harnesses stay clear.
func renderHarnessModelPolicySection(b *strings.Builder, harnesses []model.HarnessSummaryView, ver int64, savedHarness, savedModel string) {
	if len(harnesses) == 0 {
		return
	}
	var active []indexedHarnessView
	var uninstalled []indexedHarnessView
	for hi, h := range harnesses {
		item := indexedHarnessView{idx: hi, h: h}
		if isUninstalledHarness(h, savedHarness) {
			uninstalled = append(uninstalled, item)
		} else {
			active = append(active, item)
		}
	}

	b.WriteString(`<h2><span>各底座探测与双向模型权限</span><span class="subtle">严格区分「允许使用」与「允许自主调用」· 实时生效</span></h2>`)
	b.WriteString(`<div class="card" data-section="harnesses">`)
	if len(active) == 0 {
		b.WriteString(`<div class="muted" style="margin-bottom:8px">当前未检测到已安装的底座 CLI。</div>`)
	}
	for _, item := range active {
		renderSingleHarnessGroup(b, item.idx, item.h, ver, savedHarness, savedModel)
	}
	if len(uninstalled) > 0 {
		fmt.Fprintf(b, `<details class="uninstalled-harnesses" data-doro-details="uninstalled-harnesses" data-section="uninstalled-harnesses"><summary class="uninstalled-summary">未安装的底座 (%d)</summary><div class="uninstalled-body">`, len(uninstalled))
		for _, item := range uninstalled {
			renderSingleHarnessGroup(b, item.idx, item.h, ver, savedHarness, savedModel)
		}
		b.WriteString(`</div></details>`)
	}
	b.WriteString(`</div>`)
}

// renderMemorySummarySpine renders Screen 05's recent Summary Spine sliding window
// and dream cursor footer from the Segment DAG projection (read-only inspection).
// When segment timestamps are present, segments are stably ordered chronologically
// (CreatedAt ascending) before taking the last 3 nodes; zero-timestamp inputs keep
// their caller-provided ascending order.
func renderMemorySummarySpine(b *strings.Builder, segments []model.SegmentNode, dream model.DreamState) {
	b.WriteString(`<section class="card" data-section="summary-spine" data-readonly="true">`)
	b.WriteString(`<div class="row"><strong>近期摘要主干（Summary Spine · 零推理滑窗）</strong><span class="badge-muted">只读巡检</span></div>`)
	if len(segments) == 0 {
		b.WriteString(`<p class="subtle">暂无分段归档记录；对话分段封存后将自动生成交接摘要。</p>`)
	} else {
		ordered := make([]model.SegmentNode, len(segments))
		copy(ordered, segments)
		hasTimestamp := false
		for _, s := range ordered {
			if !s.CreatedAt.IsZero() {
				hasTimestamp = true
				break
			}
		}
		if hasTimestamp {
			slices.SortStableFunc(ordered, func(a, b model.SegmentNode) int {
				switch {
				case a.CreatedAt.IsZero() && b.CreatedAt.IsZero():
					return 0
				case a.CreatedAt.IsZero():
					return -1
				case b.CreatedAt.IsZero():
					return 1
				case a.CreatedAt.Before(b.CreatedAt):
					return -1
				case a.CreatedAt.After(b.CreatedAt):
					return 1
				default:
					return 0
				}
			})
		}
		start := len(ordered) - 3
		if start < 0 {
			start = 0
		}
		window := ordered[start:]
		b.WriteString(`<div class="spine-track">`)
		for i, seg := range window {
			if i > 0 {
				b.WriteString(`<span class="spine-arrow" aria-hidden="true">→</span>`)
			}
			isActiveMain := seg.Status == model.SegmentStatusActive && seg.Ref == "main"
			nodeClass := "spine-node"
			statusText := string(seg.Status)
			if isActiveMain {
				nodeClass = "spine-node spine-node-active"
				statusText = "当前主线 main · 热缓存"
			} else if slices.Contains(dream.DreamedSegmentIDs, seg.SegmentID) {
				statusText = "已封存 · 已做梦"
			} else if seg.Handoff != nil && strings.TrimSpace(seg.Handoff.Summary) != "" {
				statusText = "已封存 · 交接块就绪"
			}
			fmt.Fprintf(b, `<div class="%s" data-spine-segment="%s"><code>%s</code><span class="subtle">%s</span></div>`,
				nodeClass,
				html.EscapeString(seg.SegmentID),
				html.EscapeString(seg.SegmentID),
				html.EscapeString(statusText),
			)
		}
		b.WriteString(`</div>`)
	}
	cursorText := "尚未整理"
	if n := len(dream.DreamedSegmentIDs); n > 0 {
		cursorText = "已整理至 " + dream.DreamedSegmentIDs[n-1]
	}
	fmt.Fprintf(b, `<div class="row row-divider"><span class="subtle">做梦游标：%s · 认知存储版本 v%d</span></div>`,
		html.EscapeString(cursorText), dream.CognitionStoreVersion)
	b.WriteString(`</section>`)
}

// renderDreamCandidatesSection renders Screen 06's Dream pending-approval
// ZERO-permission candidate cards, explicitly showing zero execution privilege
// and requiring dry-run & owner approval before any rule can run.
func renderDreamCandidatesSection(b *strings.Builder, candidates []model.ReflexCandidate) {
	fmt.Fprintf(b, `<div id="panel-schedule-candidates" role="tabpanel" aria-labelledby="tab-schedule-candidates" data-section="dream-candidates" data-tab-panel="true" hidden><h2><span>待审批候选（%d · 未启用不执行）</span><span class="badge-primary">审批前零执行权</span></h2>`, len(candidates))
	if len(candidates) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无待审批做梦候选（审批前零执行权，不会进入调度器）。</div></div></div>`)
		return
	}
	for idx, cand := range candidates {
		proposedActions := "只读检查 + 本地通知"
		if len(cand.Scope.AllowedActions) > 0 {
			parts := make([]string, 0, len(cand.Scope.AllowedActions))
			for _, a := range cand.Scope.AllowedActions {
				parts = append(parts, string(a))
			}
			proposedActions = strings.Join(parts, ", ")
		}
		originLabel := string(cand.Origin)
		if originLabel == "" {
			originLabel = "dream"
		}
		fmt.Fprintf(b, `<article class="card-candidate" data-candidate-id="%s" data-zero-privilege="true">
  <div class="row">
    <div class="inline-group">
      <strong>做梦提炼的反射候选（待审批 · 当前无执行权）</strong>
      <span class="badge-amber">零执行权限</span>
    </div>
    <span class="badge-primary">候选 #%d · %s · 仅候选</span>
  </div>
  <div style="margin-top:6px"><strong>%s</strong></div>
  <p class="muted">%s</p>
  <div class="subtle" style="margin-top:4px">依据：来源 <code>%s</code> · 拟授权：<code>%s</code> · 审批前不会进入调度器</div>
  <div class="actions">`,
			html.EscapeString(cand.ID),
			idx+1,
			html.EscapeString(string(cand.Status)),
			html.EscapeString(cand.Title),
			html.EscapeString(cand.Summary),
			html.EscapeString(originLabel),
			html.EscapeString(proposedActions),
		)
		if promotedID := strings.TrimSpace(cand.PromotedRuleID); promotedID != "" {
			fmt.Fprintf(b, `<button type="button" data-doro-action="reflex.test_run" data-doro-target="%s">先试跑验证</button>
    <button type="button" class="primary" data-doro-action="reflex.enable" data-doro-target="%s">批准启用</button>`,
				html.EscapeString(promotedID),
				html.EscapeString(promotedID),
			)
		} else {
			b.WriteString(`<button type="button" disabled aria-disabled="true" data-requires-dryrun-approval="true" title="需先提升为受管规则后试跑验证，当前无执行权">先试跑验证（待提升规则）</button>
    <button type="button" class="primary" disabled aria-disabled="true" data-requires-dryrun-approval="true" title="做梦候选审批前零执行权，须经试跑与主人显式授权">批准启用（审批前零执行权）</button>`)
		}
		b.WriteString(`</div></article>`)
	}
	b.WriteString(`</div>`)
}

// RenderOfflineRecoveryHTML renders a standalone, completely offline Screen 08
// HTML document from MinimalRecoveryStatus (for native recovery / degraded
// WebView diagnostics with zero model dependency).
func RenderOfflineRecoveryHTML(status MinimalRecoveryStatus, dark bool) string {
	themeName := "light"
	if dark {
		themeName = "dark"
	}
	reason := strings.TrimSpace(status.WaitingReason)
	if reason == "" {
		reason = strings.TrimSpace(status.UnavailableReason)
	}
	if reason == "" {
		reason = "当前无可用推理模型。定时提醒、持久反射与本地设置仍照常运行；主人留言已安全落盘，恢复后自动续接。"
	}
	var b strings.Builder
	b.WriteString(`<div class="page-header"><div>`)
	b.WriteString(`<div class="page-kicker"><span class="badge-trust-system">系统 App · 本地可信</span><span>离线韧性与底座恢复</span></div>`)
	b.WriteString(`<h1 class="page-title">底座连接恢复</h1></div>`)
	if status.CoreReachable {
		b.WriteString(`<span class="badge-trust-system" data-core-reachable="true">Core 生命循环正常运行</span></div>`)

		b.WriteString(`<section class="amber-banner" data-section="offline-recovery" data-offline-lifeloop="true" data-core-reachable="true" role="status">`)
		b.WriteString(`<div class="row"><div class="inline-group"><span class="guard-dot dot-warning" aria-hidden="true"></span><strong>Core 运行中 · 暂无可用模型</strong></div>`)
		fmt.Fprintf(&b, `<span class="badge-amber">已安全落盘 · 待处理留言 (%d)</span></div>`, status.PendingQueue)
		fmt.Fprintf(&b, `<p style="margin:6px 0 0 0">%s</p>`, html.EscapeString(reason))
		fmt.Fprintf(&b, `<div class="row row-divider"><span>已保存底座 / 模型：<code>%s / %s</code></span><span>实际生效：<code>%s / %s</code></span></div>`,
			html.EscapeString(string(status.SavedHarness)), html.EscapeString(status.SavedModel),
			html.EscapeString(string(status.ActualHarness)), html.EscapeString(status.ActualModel),
		)
		b.WriteString(`</section>`)

		b.WriteString(`<section class="card" data-section="offline-core-guards">`)
		b.WriteString(`<div class="row"><strong>无模型期间仍在守护的 Core 能力</strong><span class="badge-trust-system">4 项核心能力均在线</span></div>`)
		b.WriteString(`<div class="guard-grid">`)
		fmt.Fprintf(&b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>定时提醒调度</strong></div><span class="subtle">正常运行 · 活跃提醒 %d 条</span></div>`, status.ActiveReminders)
		fmt.Fprintf(&b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>持久反射规则</strong></div><span class="subtle">%d 条运行中 · 免模型执行</span></div>`, status.ActiveReflexes)
		fmt.Fprintf(&b, `<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>按段历史落盘</strong></div><span class="subtle">只读归档完好 · 排队留言 %d 条已持久化</span></div>`, status.PendingQueue)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-success" aria-hidden="true"></span><strong>本地系统 App</strong></div><span class="subtle">记忆、反射与设置均支持离线查阅与修复</span></div>`)
		b.WriteString(`</div></section>`)
	} else {
		if strings.TrimSpace(status.WaitingReason) == "" && strings.TrimSpace(status.UnavailableReason) == "" {
			reason = "与本地 Core 守护进程的连接暂不可达，请先检查 Core 状态或通过下方 CLI 命令排查恢复。"
		}
		b.WriteString(`<span class="badge-danger" data-core-reachable="false">Core 暂不可达 · 等待重连</span></div>`)

		b.WriteString(`<section class="danger-banner" data-section="offline-recovery" data-core-offline="true" data-core-reachable="false" role="alert">`)
		b.WriteString(`<div class="row"><div class="inline-group"><span class="guard-dot dot-danger" aria-hidden="true"></span><strong>Core 暂不可达 · 本地只读诊断</strong></div>`)
		b.WriteString(`<span class="badge-danger">Core 连接已断开</span></div>`)
		fmt.Fprintf(&b, `<p style="margin:6px 0 0 0">%s</p>`, html.EscapeString(reason))
		if strings.TrimSpace(status.LastError) != "" {
			fmt.Fprintf(&b, `<div class="row row-divider"><span>最近错误：<code>%s</code></span></div>`, html.EscapeString(status.LastError))
		}
		b.WriteString(`</section>`)

		b.WriteString(`<section class="card" data-section="offline-core-guards">`)
		b.WriteString(`<div class="row"><strong>Core 能力状态（当前未连通）</strong><span class="badge-danger">等待 Core 重连后核实</span></div>`)
		b.WriteString(`<div class="guard-grid">`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>定时提醒调度</strong></div><span class="subtle">Core 未连接 · 无法核实实时调度</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>持久反射规则</strong></div><span class="subtle">Core 未连接 · 无法核实实时运行态</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-muted" aria-hidden="true"></span><strong>按段历史落盘</strong></div><span class="subtle">需待 Core 恢复连接后读写</span></div>`)
		b.WriteString(`<div class="guard-tile"><div class="inline-group"><span class="guard-dot dot-warning" aria-hidden="true"></span><strong>离线恢复通道</strong></div><span class="subtle">可使用下方 CLI 命令检查并恢复 Core</span></div>`)
		b.WriteString(`</div></section>`)
	}

	if len(status.CLICommands) > 0 {
		b.WriteString(`<section class="card" data-section="offline-cli-commands"><strong>离线 CLI 恢复命令</strong><div class="stack" style="margin-top:8px">`)
		for _, cmd := range status.CLICommands {
			fmt.Fprintf(&b, `<div><code>%s</code></div>`, html.EscapeString(cmd))
		}
		b.WriteString(`</div></section>`)
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:;">
<title>Dorothy 离线恢复与生命循环</title>
<style>%s</style>
</head>
<body data-system-app="offline-recovery" data-offline="true" data-theme="%s" data-trust-domain="system">
<div id="doro-app-root">%s</div>
</body>
</html>`,
		buildSystemAppStyles(dark, model.DefaultFontSize, ""),
		themeName,
		b.String(),
	)
}
