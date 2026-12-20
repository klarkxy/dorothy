package ui

import (
	"fmt"
	"html"
	"strings"

	"dorothy/internal/model"
)

// RenderSystemAppHTML renders a completely offline, zero-network-dependency
// local HTML document for one of Dorothy's built-in system WebView Apps
// (Settings, Memory, Schedule, or Board). It strictly consumes sanitized
// projections and NEVER embeds IPC endpoints, bearer tokens, raw credentials,
// or internal ACP session secrets (V2-07, V2-43, V2-44).
func RenderSystemAppHTML(appID string, proj SystemAppProjection, dark bool) string {
	bg, fg, card, muted, accent, warnBg, warnFg := "#FAF7F4", "#2B2127", "#FFFFFF", "#5D4E57", "#A83862", "#FDF2F4", "#9E2A4B"
	if dark {
		bg, fg, card, muted, accent, warnBg, warnFg = "#161317", "#F1E9ED", "#1F1A20", "#C2B3BC", "#E58AAA", "#2D1820", "#F3A3B8"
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

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:;">
<title>Dorothy 系统 App - %s</title>
<style>
  * { box-sizing: border-box; }
  body { margin: 0; padding: 16px; background: %s; color: %s; font: 13.5px/1.55 system-ui, -apple-system, sans-serif; }
  h1 { font-size: 16px; margin: 0 0 6px 0; }
  h2 { font-size: 13px; margin: 14px 0 8px 0; color: %s; text-transform: none; }
  .muted { color: %s; font-size: 12px; margin: 0 0 10px 0; }
  .card { background: %s; border: 1px solid rgba(128,128,128,0.22); border-radius: 10px; padding: 12px; margin-bottom: 10px; }
  .row { display: flex; justify-content: space-between; align-items: baseline; gap: 8px; padding: 4px 0; }
  .badge { display: inline-block; padding: 1px 7px; border-radius: 99px; background: %s; color: #fff; font-size: 11px; }
  .badge-muted { display: inline-block; padding: 1px 7px; border-radius: 99px; background: rgba(128,128,128,0.18); color: %s; font-size: 11px; }
  .warn { background: %s; color: %s; border: 1px solid rgba(158,42,75,0.28); border-radius: 10px; padding: 10px 12px; margin-bottom: 10px; font-size: 12px; }
  code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11.5px; }
  .quote { border-left: 2px solid %s; padding-left: 8px; margin: 6px 0; color: %s; font-size: 12px; }
</style>
</head>
<body data-system-app="%s" data-offline="true">%s</body>
</html>`,
		html.EscapeString(title),
		bg, fg, muted, muted, card, accent, fg, warnBg, warnFg, accent, muted,
		html.EscapeString(appID),
		body.String(),
	)
}

func renderSystemSettingsBody(b *strings.Builder, proj SystemAppProjection) {
	b.WriteString(`<h1>设置（系统 App）</h1>`)
	b.WriteString(`<p class="muted">共用自描述配置服务与业务事件 · 无需 App Context、外部 Bridge 或模型推理</p>`)

	ver := int64(1)
	theme := proj.Base.Theme
	fontSize := proj.Base.FontSize
	fontFamily := proj.Base.FontFamily
	savedHarness := string(proj.Base.HarnessKind)
	savedModel := proj.Base.Model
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
		if proj.ConfigView.Saved != nil {
			savedHarness = string(proj.ConfigView.Saved.Harness)
			savedModel = proj.ConfigView.Saved.Model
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

	b.WriteString(`<h2>受保护凭据状态</h2><div class="card" data-section="secrets">`)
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
	b.WriteString(`</div>`)

	if len(proj.ConfigHistory) > 0 {
		b.WriteString(`<h2>配置历史与回退</h2><div class="card" data-section="history">`)
		start := len(proj.ConfigHistory) - 5
		if start < 0 {
			start = 0
		}
		for i := len(proj.ConfigHistory) - 1; i >= start; i-- {
			rev := proj.ConfigHistory[i]
			fmt.Fprintf(b, `<div class="row"><span><strong>v%d</strong> · %s (%s)</span><span class="badge-muted">%s</span></div>`,
				rev.Version, html.EscapeString(rev.Source), html.EscapeString(rev.Reason), html.EscapeString(rev.Effective))
		}
		b.WriteString(`</div>`)
	}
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

	fmt.Fprintf(b, `<h2>长期约定（%d）</h2>`, len(proj.Agreements))
	if len(proj.Agreements) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期约定。</div></div>`)
	} else {
		for _, ag := range proj.Agreements {
			if !ag.Active {
				continue
			}
			fmt.Fprintf(b, `<div class="card" data-agreement-id="%s">
  <div><strong>%s</strong> <span class="badge">master 原话核验</span></div>
  <div class="quote">原话（<code>%s</code>）：“%s”</div>
</div>`,
				html.EscapeString(ag.ID),
				html.EscapeString(ag.Text),
				html.EscapeString(ag.SourceMsgID),
				html.EscapeString(ag.SourceQuote),
			)
		}
	}

	fmt.Fprintf(b, `<h2>长期认知（%d · 存储版本 v%d）</h2>`, len(proj.Cognitions), proj.Dream.CognitionStoreVersion)
	if len(proj.Cognitions) == 0 {
		b.WriteString(`<div class="card"><div class="muted">暂无长期认知。</div></div>`)
	} else {
		for _, cg := range proj.Cognitions {
			if !cg.Active {
				continue
			}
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
			b.WriteString(`</div>`)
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
</div>`,
				html.EscapeString(rem.ID), html.EscapeString(rem.Text), html.EscapeString(string(rem.Status)), html.EscapeString(sched))
		}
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
			b.WriteString(`</div>`)
		}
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
</div>`,
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.Title), html.EscapeString(t.Status),
				html.EscapeString(t.ID), t.Version, html.EscapeString(t.UpdatedBy))
		}
		return
	}
	for _, t := range proj.Base.Tasks {
		fmt.Fprintf(b, `<div class="card" data-task-id="%s">
  <div class="row"><strong>%s</strong><span class="badge">%s</span></div>
  <div class="muted">ID: <code>%s</code></div>
</div>`,
			html.EscapeString(t.ID), html.EscapeString(t.Title), html.EscapeString(t.Status), html.EscapeString(t.ID))
	}
}
