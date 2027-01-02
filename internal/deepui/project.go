package deepui

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"dorothy/internal/model"
)

// ProjectOptions controls how deepui-lang source is projected into a restricted
// model.NormalizedViewLayout shared by native Go UI and side WebView renderers.
type ProjectOptions struct {
	// SchemaVersion defaults to model.GeneratedViewSchemaVersion when 0.
	// Any non-zero unsupported version fails closed and degrades cleanly.
	SchemaVersion int
	// Limits bounds source bytes, statements, depth, nodes, tables, and formulas.
	Limits Limits
	// EnvOverride supplies user-edited control values on top of InitialEnv().
	EnvOverride map[string]Value
	// AllowPartial permits streaming placeholders without degrading the card.
	AllowPartial bool
	// RowObjectRefs optionally maps 0-based table row indices to verified object refs.
	RowObjectRefs map[int]model.GeneratedViewObjectRef
	// FieldMappings optionally records explicit column/slot -> source field bindings.
	FieldMappings []model.FieldMapping
}

var (
	reRawHTMLTag      = regexp.MustCompile(`(?i)</?(script|iframe|object|embed|svg|img|style|link|form|input|button|a|meta|base|body|html|div|span|template|math|video|audio|textarea)\b|<!--|<!doctype\b`)
	reInlineEventAttr = regexp.MustCompile(`(?i)\bon[a-z]{2,20}\s*=`)
	reIPCOrBridge     = regexp.MustCompile(`(?i)(ipc://|doro://|dorothy://|chrome\.webview|webkit\.messagehandlers|__doro_ipc__|postmessage\s*\()`)
	reDangerousScheme = regexp.MustCompile(`(?i)(javascript:|vbscript:|data:|file://|http://|https://|exec://|cmd://|shell://)`)
	reShellCommand    = regexp.MustCompile(`(?i)(\b(?:sh|bash|zsh|pwsh|powershell)\s+-(?:c|command)\b|\bcmd(?:\.exe)?\s+/c\b)`)
	reWinAbsPath      = regexp.MustCompile(`(?i)(^|[\s"'(=])[a-z]:\\`)
	reUNCPath         = regexp.MustCompile(`(^|[\s"'(=])\\\\[a-zA-Z0-9_.-]+\\`)
	reUnixSystemPath  = regexp.MustCompile(`(^|[\s"'(=])/(etc|usr|var|proc|sys|home|Users|tmp|bin|sbin|opt|root)/`)
	rePathTraversal   = regexp.MustCompile(`(^|[\s"'(=/\\])\.\.[/\\]`)

	reSecretBearer   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	reSecretOwnerEnv = regexp.MustCompile(`(?i)\b(?:DOROTHY|DORO)_OWNER_TOKEN\s*=\s*[^\s"']+`)
	reSecretKeyPair  = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|secret|password|token)\s*[:=]\s*["']?[^\s"',;]{6,}["']?`)
	reSecretPrefix   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})`)
)

// ValidateSafeText rejects raw HTML, inline event handlers, IPC/WebView bridges,
// executable command payloads, external resource URLs, and arbitrary filesystem
// resource paths so generated views remain strictly data-only (GV-01, D166).
func ValidateSafeText(s string) (bool, string) {
	if s == "" {
		return true, ""
	}
	if strings.ContainsRune(s, 0) {
		return false, "unsafe_nul_byte"
	}
	if reRawHTMLTag.MatchString(s) || reInlineEventAttr.MatchString(s) {
		return false, "unsafe_raw_html"
	}
	if reIPCOrBridge.MatchString(s) {
		return false, "unsafe_ipc_reference"
	}
	if reDangerousScheme.MatchString(s) {
		return false, "unsafe_resource_scheme"
	}
	if reShellCommand.MatchString(s) {
		return false, "unsafe_executable_command"
	}
	if reWinAbsPath.MatchString(s) || reUNCPath.MatchString(s) || reUnixSystemPath.MatchString(s) || rePathTraversal.MatchString(s) {
		return false, "unsafe_resource_path"
	}
	return true, ""
}

// RedactSummary strips sensitive credential tokens and unsafe HTML/script
// patterns from a plain-text summary so it is safe for logs, read-only detail,
// and segment handoffs.
func RedactSummary(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reSecretBearer.ReplaceAllString(s, "Bearer [REDACTED]")
	s = reSecretOwnerEnv.ReplaceAllString(s, "DOROTHY_OWNER_TOKEN=[REDACTED]")
	s = reSecretKeyPair.ReplaceAllString(s, "$1=[REDACTED]")
	s = reSecretPrefix.ReplaceAllString(s, "[REDACTED]")
	if ok, _ := ValidateSafeText(s); !ok {
		return "[内容已降级：包含受限或不可安全渲染的文本]"
	}
	if maxRunes > 0 {
		runes := []rune(s)
		if len(runes) > maxRunes {
			s = string(runes[:maxRunes]) + "…"
		}
	}
	return s
}

// Project parses deepui-lang source with bounded limits and projects it into a
// restricted model.NormalizedViewLayout. Unknown schema versions, cycles,
// syntax errors, disallowed components, unsafe content, or any limit overflow
// locally degrade the layout without panicking or affecting sibling content.
func Project(src string, opts ProjectOptions) model.NormalizedViewLayout {
	lim := opts.Limits.withDefaults()
	schemaVer := opts.SchemaVersion
	if schemaVer == 0 {
		schemaVer = model.GeneratedViewSchemaVersion
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(schemaVer) {
		return degradedLayout(
			model.GeneratedViewSchemaVersion,
			fmt.Sprintf("unsupported_schema_version:%d", schemaVer),
			"",
			model.LayoutStats{SourceBytes: len(src)},
		)
	}
	doc := ParseWithLimits(src, lim)
	return ProjectDoc(doc, src, opts)
}

// ProjectDoc projects an already-parsed Doc into a restricted NormalizedViewLayout.
func ProjectDoc(doc *Doc, rawSource string, opts ProjectOptions) model.NormalizedViewLayout {
	lim := opts.Limits.withDefaults()
	schemaVer := opts.SchemaVersion
	if schemaVer == 0 {
		schemaVer = model.GeneratedViewSchemaVersion
	}
	stats := model.LayoutStats{SourceBytes: len(rawSource)}
	if doc != nil {
		stats.Statements = doc.StatementCount
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(schemaVer) {
		return degradedLayout(model.GeneratedViewSchemaVersion, fmt.Sprintf("unsupported_schema_version:%d", schemaVer), "", stats)
	}
	if doc == nil {
		return degradedLayout(schemaVer, "empty_document", "", stats)
	}
	if len(rawSource) > lim.MaxSourceBytes {
		return degradedLayout(schemaVer, fmt.Sprintf("source_limit_exceeded:%d", lim.MaxSourceBytes), doc.Title, stats)
	}
	if doc.StatementCount > lim.MaxStatements {
		return degradedLayout(schemaVer, fmt.Sprintf("statement_limit_exceeded:%d", lim.MaxStatements), doc.Title, stats)
	}
	if len(doc.Problems) > 0 {
		if !opts.AllowPartial || !onlyUnresolvedProblems(doc) {
			reasons := make([]string, 0, len(doc.Problems))
			for _, p := range doc.Problems {
				reasons = append(reasons, fmt.Sprintf("line %d: %s", p.Line, p.Message))
			}
			return degradedLayoutMulti(schemaVer, reasons, doc.Title, stats)
		}
	}
	if !opts.AllowPartial && (doc.Incomplete || len(doc.Dropped) > 0) {
		reasons := make([]string, 0, len(doc.Dropped)+1)
		for _, d := range doc.Dropped {
			reasons = append(reasons, fmt.Sprintf("dropped line %d: %s", d.Line, d.Message))
		}
		if doc.Incomplete {
			reasons = append(reasons, "incomplete_statement")
		}
		return degradedLayoutMulti(schemaVer, reasons, doc.Title, stats)
	}
	if doc.Root == nil {
		return degradedLayout(schemaVer, "missing_root", doc.Title, stats)
	}
	if ok, reason := ValidateSafeText(doc.Title); !ok {
		return degradedLayout(schemaVer, reason+":title", "", stats)
	}
	if len(doc.Title) > lim.MaxStringBytes {
		return degradedLayout(schemaVer, "string_limit_exceeded:title", "", stats)
	}

	env := doc.InitialEnv()
	if len(opts.EnvOverride) > 0 {
		merged := make(map[string]Value, len(env.Values)+len(opts.EnvOverride))
		for k, v := range env.Values {
			merged[k] = v
		}
		for k, v := range opts.EnvOverride {
			merged[k] = v
		}
		env.Values = merged
	}

	p := &projector{
		doc:           doc,
		env:           env,
		lim:           lim,
		opts:          opts,
		stats:         stats,
		seenControlID: map[string]bool{},
	}
	root, ok := p.projectNode(doc.Root, 1, "n0")
	if !ok || len(p.degradeReasons) > 0 {
		return degradedLayoutMulti(schemaVer, p.degradeReasons, doc.Title, p.stats)
	}

	summary := buildRedactedSummary(doc.Title, &root, p.controls)
	mappings := make([]model.FieldMapping, len(opts.FieldMappings))
	copy(mappings, opts.FieldMappings)

	return model.NormalizedViewLayout{
		SchemaVersion:   schemaVer,
		Title:           strings.TrimSpace(doc.Title),
		Root:            &root,
		Controls:        p.controls,
		FieldMappings:   mappings,
		RedactedSummary: summary,
		Degraded:        false,
		Stats:           p.stats,
	}
}

func onlyUnresolvedProblems(doc *Doc) bool {
	if doc == nil || len(doc.Problems) == 0 {
		return true
	}
	for _, p := range doc.Problems {
		if !strings.HasPrefix(p.Message, "unknown name ") {
			return false
		}
	}
	return true
}

func degradedLayout(schemaVer int, reason, title string, stats model.LayoutStats) model.NormalizedViewLayout {
	return degradedLayoutMulti(schemaVer, []string{reason}, title, stats)
}

func degradedLayoutMulti(schemaVer int, reasons []string, title string, stats model.LayoutStats) model.NormalizedViewLayout {
	safeTitle := RedactSummary(title, 120)
	summary := "视图已局部降级"
	if safeTitle != "" {
		summary = safeTitle + "（视图已局部降级）"
	}
	cleanReasons := make([]string, 0, len(reasons))
	seen := map[string]bool{}
	for _, r := range reasons {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		cleanReasons = append(cleanReasons, r)
	}
	if len(cleanReasons) == 0 {
		cleanReasons = []string{"degraded"}
	}
	return model.NormalizedViewLayout{
		SchemaVersion:   schemaVer,
		Title:           safeTitle,
		Root:            nil,
		RedactedSummary: summary,
		Degraded:        true,
		DegradeReasons:  cleanReasons,
		Stats:           stats,
	}
}

type projector struct {
	doc            *Doc
	env            Env
	lim            Limits
	opts           ProjectOptions
	stats          model.LayoutStats
	controls       []model.ControlDescriptor
	seenControlID  map[string]bool
	degradeReasons []string
}

func (p *projector) fail(reason string) bool {
	p.degradeReasons = append(p.degradeReasons, reason)
	return false
}

func (p *projector) checkText(field, text string) bool {
	if len(text) > p.lim.MaxStringBytes {
		return p.fail(fmt.Sprintf("string_limit_exceeded:%s", field))
	}
	if ok, reason := ValidateSafeText(text); !ok {
		return p.fail(reason + ":" + field)
	}
	return true
}

func (p *projector) checkProjectedValue(field string, pv model.ProjectedValue) bool {
	switch pv.Kind {
	case model.ProjectedValString:
		return p.checkText(field, pv.Str)
	case model.ProjectedValList:
		for _, item := range pv.List {
			if !p.checkProjectedValue(field, item) {
				return false
			}
		}
	}
	return true
}

func (p *projector) resolveProp(prop Prop) (model.ProjectedValue, bool, bool) {
	if !prop.IsSet() {
		return model.ProjectedNull(), false, true
	}
	if prop.Formula == "" {
		if prop.Lit.Kind == ValNumber && (math.IsNaN(prop.Lit.Num) || math.IsInf(prop.Lit.Num, 0)) {
			return model.ProjectedNull(), true, true
		}
		pv := toProjectedValue(prop.Lit)
		if !p.checkProjectedValue("value", pv) {
			return model.ProjectedNull(), true, false
		}
		return pv, false, true
	}
	p.stats.FormulaCount++
	if p.stats.FormulaCount > p.lim.MaxFormulaCount {
		p.fail(fmt.Sprintf("formula_count_limit_exceeded:%d", p.lim.MaxFormulaCount))
		return model.ProjectedNull(), true, false
	}
	remaining := p.lim.MaxFormulaEvalSteps - p.stats.FormulaEvalSteps
	if remaining <= 0 {
		p.fail(fmt.Sprintf("formula_eval_limit_exceeded:%d", p.lim.MaxFormulaEvalSteps))
		return model.ProjectedNull(), true, false
	}
	v, steps, err := EvalWithLimits(prop.Formula, p.env, remaining)
	p.stats.FormulaEvalSteps += steps
	if err != nil {
		if strings.Contains(err.Error(), "exceeds limit") || strings.Contains(err.Error(), "refers to itself") {
			p.fail("formula_error:" + err.Error())
			return model.ProjectedNull(), true, false
		}
		// Missing/unresolved formula operands mark Unknown rather than faking zero.
		return model.ProjectedNull(), true, true
	}
	if v.Kind == ValNumber && (math.IsNaN(v.Num) || math.IsInf(v.Num, 0)) {
		return model.ProjectedNull(), true, true
	}
	pv := toProjectedValue(v)
	if !p.checkProjectedValue("formula_result", pv) {
		return model.ProjectedNull(), true, false
	}
	return pv, false, true
}

func toProjectedValue(v Value) model.ProjectedValue {
	switch v.Kind {
	case ValNull:
		return model.ProjectedNull()
	case ValNumber:
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return model.ProjectedNull()
		}
		return model.ProjectedNumber(v.Num, v.String())
	case ValString:
		return model.ProjectedString(v.Str)
	case ValBool:
		return model.ProjectedBool(v.Bool)
	case ValList:
		items := make([]model.ProjectedValue, len(v.List))
		for i, el := range v.List {
			items[i] = toProjectedValue(el)
		}
		return model.ProjectedList(items...)
	default:
		return model.ProjectedNull()
	}
}

func (p *projector) stableName(n *Node) (string, bool) {
	if n == nil {
		return "", false
	}
	if id := strings.TrimSpace(n.ID); id != "" {
		return id, true
	}
	if p.doc != nil && p.doc.DeclaredNames != nil {
		if name := strings.TrimSpace(p.doc.DeclaredNames[n]); name != "" && name != "root" {
			return name, true
		}
	}
	return "", false
}

func (p *projector) registerControl(desc model.ControlDescriptor) bool {
	if desc.Stable {
		if !p.checkText("control_id", desc.ControlID) {
			return false
		}
		if p.seenControlID[desc.ControlID] {
			return p.fail("duplicate_control_id:" + desc.ControlID)
		}
		p.seenControlID[desc.ControlID] = true
	}
	p.controls = append(p.controls, desc)
	return true
}

func (p *projector) projectNode(n *Node, depth int, pathID string) (model.ProjectedNode, bool) {
	if n == nil {
		return model.ProjectedNode{}, p.fail("nil_node")
	}
	if depth > p.lim.MaxTreeDepth {
		return model.ProjectedNode{}, p.fail(fmt.Sprintf("tree_depth_limit_exceeded:%d", p.lim.MaxTreeDepth))
	}
	if depth > p.stats.MaxDepth {
		p.stats.MaxDepth = depth
	}
	p.stats.NodeCount++
	if p.stats.NodeCount > p.lim.MaxNodeCount {
		return model.ProjectedNode{}, p.fail(fmt.Sprintf("node_count_limit_exceeded:%d", p.lim.MaxNodeCount))
	}

	mappedType, allowed := mapProjectedType(n.Type)
	if !allowed {
		return model.ProjectedNode{}, p.fail("disallowed_component:" + string(n.Type))
	}

	stableID, isStable := p.stableName(n)
	nodeID := "anon/" + pathID
	if isStable {
		nodeID = stableID
	}

	if !p.checkText("label", n.Label) || !p.checkText("unit", n.Unit) ||
		!p.checkText("delta_label", n.DeltaLabel) || !p.checkText("delta_tone", n.DeltaTone) ||
		!p.checkText("placeholder", n.PlaceholderText) || !p.checkText("custom_placeholder", n.CustomPlaceholder) {
		return model.ProjectedNode{}, false
	}

	out := model.ProjectedNode{
		NodeID:     nodeID,
		StableID:   isStable,
		Type:       mappedType,
		Label:      n.Label,
		Unit:       n.Unit,
		DeltaLabel: n.DeltaLabel,
		DeltaTone:  n.DeltaTone,
	}

	if n.Text.IsSet() {
		v, unk, ok := p.resolveProp(n.Text)
		if !ok {
			return model.ProjectedNode{}, false
		}
		out.Text = v.Display
		out.Unknown = out.Unknown || unk
	}
	if n.Tone.IsSet() {
		v, _, ok := p.resolveProp(n.Tone)
		if !ok {
			return model.ProjectedNode{}, false
		}
		if !p.checkText("tone", v.Display) {
			return model.ProjectedNode{}, false
		}
		out.Tone = v.Display
	}
	if n.Caption.IsSet() {
		v, _, ok := p.resolveProp(n.Caption)
		if !ok {
			return model.ProjectedNode{}, false
		}
		if !p.checkText("caption", v.Display) {
			return model.ProjectedNode{}, false
		}
		out.Caption = v.Display
	}

	switch n.Type {
	case TypePlaceholder:
		if !p.opts.AllowPartial {
			return model.ProjectedNode{}, p.fail("unresolved_placeholder")
		}
		var ph model.ProjectedPlaceholder
		if n.Placeholder != nil {
			if exp, ok := mapProjectedType(n.Placeholder.Expect); ok {
				ph.Expect = exp
			}
			ph.Awaiting = append([]string(nil), n.Placeholder.Awaiting...)
		}
		out.Placeholder = &ph
		return out, true

	case TypeStack, TypeRow, TypeTabs:
		out.Children = make([]model.ProjectedNode, 0, len(n.Children))
		tabLabels := make([]string, 0, len(n.Children))
		for i, ch := range n.Children {
			child, ok := p.projectNode(ch, depth+1, fmt.Sprintf("%s.%d", pathID, i))
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Children = append(out.Children, child)
			if n.Type == TypeTabs {
				lbl := child.Label
				if lbl == "" {
					lbl = fmt.Sprintf("tab-%d", i)
				}
				tabLabels = append(tabLabels, lbl)
			}
		}
		if n.Type == TypeTabs {
			defVal := model.ProjectedString("")
			if len(tabLabels) > 0 {
				defVal = model.ProjectedString(tabLabels[0])
			}
			desc := model.ControlDescriptor{
				ControlID:    stableID,
				EphemeralID:  "anon/" + pathID,
				Stable:       isStable,
				NodeType:     model.ProjectedNodeTabs,
				Label:        n.Label,
				ValueKind:    model.ControlValueString,
				DefaultValue: defVal,
				Constraint: model.ControlConstraint{
					AllowedValues: tabLabels,
				},
			}
			if !p.registerControl(desc) {
				return model.ProjectedNode{}, false
			}
			out.Control = &desc
		}
		return out, true

	case TypeMetric:
		v, unk, ok := p.resolveProp(n.Value)
		if !ok {
			return model.ProjectedNode{}, false
		}
		out.Value = &v
		out.Unknown = out.Unknown || unk
		if n.Delta.IsSet() {
			dv, dunk, ok := p.resolveProp(n.Delta)
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Delta = &dv
			out.Unknown = out.Unknown || dunk
		}
		if n.Target.IsSet() {
			tv, _, ok := p.resolveProp(n.Target)
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Target = &tv
		}
		return out, true

	case TypeProgress:
		if n.Percent.IsSet() {
			pv, unk, ok := p.resolveProp(n.Percent)
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Percent = &pv
			out.Unknown = out.Unknown || unk
		}
		if n.Value.IsSet() {
			vv, unk, ok := p.resolveProp(n.Value)
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Value = &vv
			out.Unknown = out.Unknown || unk
		}
		if n.Max.IsSet() {
			mv, _, ok := p.resolveProp(n.Max)
			if !ok {
				return model.ProjectedNode{}, false
			}
			out.Max = &mv
		}
		if n.ValueLabel.IsSet() {
			lv, _, ok := p.resolveProp(n.ValueLabel)
			if !ok {
				return model.ProjectedNode{}, false
			}
			if !p.checkText("value_label", lv.Display) {
				return model.ProjectedNode{}, false
			}
			out.ValueLabel = lv.Display
		}
		return out, true

	case TypeTable:
		if !p.projectTable(n, &out, stableID, isStable, pathID) {
			return model.ProjectedNode{}, false
		}
		return out, true

	case TypeSteps:
		out.Collapsible = n.Collapsible
		out.StepItems = make([]model.ProjectedStepItem, 0, len(n.StepItems))
		for _, item := range n.StepItems {
			if !p.checkText("step_label", item.Label) {
				return model.ProjectedNode{}, false
			}
			st, _, ok := p.resolveProp(item.Status)
			if !ok {
				return model.ProjectedNode{}, false
			}
			det, _, ok := p.resolveProp(item.Detail)
			if !ok {
				return model.ProjectedNode{}, false
			}
			tm, _, ok := p.resolveProp(item.Time)
			if !ok {
				return model.ProjectedNode{}, false
			}
			if !p.checkText("step_status", st.Display) || !p.checkText("step_detail", det.Display) || !p.checkText("step_time", tm.Display) {
				return model.ProjectedNode{}, false
			}
			out.StepItems = append(out.StepItems, model.ProjectedStepItem{
				Label:  item.Label,
				Status: st.Display,
				Detail: det.Display,
				Time:   tm.Display,
			})
		}
		return out, true

	case TypeSlider, TypeNumber:
		if !p.projectNumericControl(n, &out, mappedType, stableID, isStable, pathID) {
			return model.ProjectedNode{}, false
		}
		return out, true

	case TypeChoice, TypeOptions:
		if !p.projectChoiceControl(n, &out, mappedType, stableID, isStable, pathID) {
			return model.ProjectedNode{}, false
		}
		return out, true

	case TypeToggle:
		v, _, ok := p.resolveProp(n.Value)
		if !ok {
			return model.ProjectedNode{}, false
		}
		defVal := model.ProjectedBool(v.Kind == model.ProjectedValBool && v.Bool != nil && *v.Bool)
		out.Value = &defVal
		desc := model.ControlDescriptor{
			ControlID:    stableID,
			EphemeralID:  "anon/" + pathID,
			Stable:       isStable,
			NodeType:     model.ProjectedNodeToggle,
			Label:        n.Label,
			ValueKind:    model.ControlValueBool,
			DefaultValue: defVal,
		}
		if !p.registerControl(desc) {
			return model.ProjectedNode{}, false
		}
		out.Control = &desc
		return out, true

	case TypeInput:
		v, _, ok := p.resolveProp(n.Value)
		if !ok {
			return model.ProjectedNode{}, false
		}
		defVal := model.ProjectedString(v.Display)
		out.Value = &defVal
		desc := model.ControlDescriptor{
			ControlID:    stableID,
			EphemeralID:  "anon/" + pathID,
			Stable:       isStable,
			NodeType:     model.ProjectedNodeInput,
			Label:        n.Label,
			ValueKind:    model.ControlValueString,
			DefaultValue: defVal,
			Constraint: model.ControlConstraint{
				MaxLength: n.MaxLength,
				ReadOnly:  n.ReadOnly,
			},
		}
		if !p.registerControl(desc) {
			return model.ProjectedNode{}, false
		}
		out.Control = &desc
		return out, true

	case TypeSubmit:
		desc := model.ControlDescriptor{
			ControlID:    stableID,
			EphemeralID:  "anon/" + pathID,
			Stable:       isStable,
			NodeType:     model.ProjectedNodeSubmit,
			Label:        n.Label,
			ValueKind:    model.ControlValueAction,
			DefaultValue: model.ProjectedNull(),
		}
		if !p.registerControl(desc) {
			return model.ProjectedNode{}, false
		}
		out.Control = &desc
		return out, true
	}

	return out, true
}

func (p *projector) projectTable(n *Node, out *model.ProjectedNode, stableID string, isStable bool, pathID string) bool {
	p.stats.TableCount++
	if len(n.Columns) > p.lim.MaxTableColumns {
		return p.fail(fmt.Sprintf("table_columns_limit_exceeded:%d", p.lim.MaxTableColumns))
	}
	if len(n.Rows) > p.lim.MaxTableRows {
		return p.fail(fmt.Sprintf("table_rows_limit_exceeded:%d", p.lim.MaxTableRows))
	}
	if len(n.Columns) > p.stats.MaxTableCols {
		p.stats.MaxTableCols = len(n.Columns)
	}
	if len(n.Rows) > p.stats.MaxTableRows {
		p.stats.MaxTableRows = len(n.Rows)
	}

	out.Sortable = n.Sortable
	out.Filterable = true
	out.FreezeFirstColumn = n.FreezeFirstColumn
	for _, idx := range n.HighlightRows {
		if idx >= 0 && idx < len(n.Rows) {
			out.HighlightRows = append(out.HighlightRows, idx)
		}
	}
	out.Columns = make([]model.ProjectedTableColumn, 0, len(n.Columns))
	colKeys := make([]string, 0, len(n.Columns))
	for i, col := range n.Columns {
		key := strings.TrimSpace(col.Key)
		if key == "" {
			key = fmt.Sprintf("c%d", i)
		}
		if !p.checkText("col_key", key) || !p.checkText("col_label", col.Label) || !p.checkText("col_format", col.Format) || !p.checkText("col_currency", col.Currency) {
			return false
		}
		out.Columns = append(out.Columns, model.ProjectedTableColumn{
			Key:        key,
			Label:      col.Label,
			Format:     col.Format,
			Currency:   col.Currency,
			Filterable: true,
			Sortable:   true,
		})
		colKeys = append(colKeys, key)
	}

	out.Rows = make([]model.ProjectedTableRow, 0, len(n.Rows))
	for rIdx, row := range n.Rows {
		if len(row) > p.lim.MaxTableColumns {
			return p.fail(fmt.Sprintf("table_columns_limit_exceeded:%d", p.lim.MaxTableColumns))
		}
		p.stats.TableCells += len(row)
		if p.stats.TableCells > p.lim.MaxTableCells {
			return p.fail(fmt.Sprintf("table_cells_limit_exceeded:%d", p.lim.MaxTableCells))
		}
		cells := make([]model.ProjectedTableCell, 0, len(row))
		for _, c := range row {
			if c.Badge != nil {
				bt, unk, ok := p.resolveProp(c.Badge.Text)
				if !ok {
					return false
				}
				tone, _, ok := p.resolveProp(c.Badge.Tone)
				if !ok {
					return false
				}
				if !p.checkText("badge_text", bt.Display) || !p.checkText("badge_tone", tone.Display) {
					return false
				}
				cells = append(cells, model.ProjectedTableCell{
					Value:     bt,
					Unknown:   unk || bt.Kind == model.ProjectedValNull,
					BadgeText: bt.Display,
					BadgeTone: tone.Display,
				})
				continue
			}
			val, unk, ok := p.resolveProp(c.Value)
			if !ok {
				return false
			}
			cells = append(cells, model.ProjectedTableCell{
				Value:   val,
				Unknown: unk || val.Kind == model.ProjectedValNull,
			})
		}
		rowID := fmt.Sprintf("row-%d", rIdx)
		var objRef *model.GeneratedViewObjectRef
		if p.opts.RowObjectRefs != nil {
			if ref, exists := p.opts.RowObjectRefs[rIdx]; exists {
				copied := ref
				objRef = &copied
				if strings.TrimSpace(ref.ObjectID) != "" {
					rowID = ref.ObjectID
				}
			}
		}
		out.Rows = append(out.Rows, model.ProjectedTableRow{
			RowID:     rowID,
			ObjectRef: objRef,
			Cells:     cells,
		})
	}

	desc := model.ControlDescriptor{
		ControlID:    stableID,
		EphemeralID:  "anon/" + pathID,
		Stable:       isStable,
		NodeType:     model.ProjectedNodeTable,
		Label:        out.Caption,
		ValueKind:    model.ControlValueString,
		DefaultValue: model.ProjectedNull(),
		Constraint: model.ControlConstraint{
			AllowedValues: colKeys,
		},
	}
	if !p.registerControl(desc) {
		return false
	}
	out.Control = &desc
	return true
}

func (p *projector) projectNumericControl(n *Node, out *model.ProjectedNode, mappedType model.ProjectedNodeType, stableID string, isStable bool, pathID string) bool {
	val, unk, ok := p.resolveProp(n.Value)
	if !ok {
		return false
	}
	out.Value = &val
	out.Unknown = out.Unknown || unk

	var minPtr, maxPtr, stepPtr *float64
	if n.Min.IsSet() {
		mv, _, ok := p.resolveProp(n.Min)
		if !ok {
			return false
		}
		if mv.Num != nil {
			x := *mv.Num
			minPtr = &x
		}
	}
	if n.Max.IsSet() {
		mv, _, ok := p.resolveProp(n.Max)
		if !ok {
			return false
		}
		if mv.Num != nil {
			x := *mv.Num
			maxPtr = &x
		}
	}
	if n.Step.IsSet() {
		sv, _, ok := p.resolveProp(n.Step)
		if !ok {
			return false
		}
		if sv.Num != nil {
			x := *sv.Num
			stepPtr = &x
		}
	}
	if minPtr != nil && maxPtr != nil && *minPtr > *maxPtr {
		return p.fail("invalid_numeric_bounds")
	}

	desc := model.ControlDescriptor{
		ControlID:    stableID,
		EphemeralID:  "anon/" + pathID,
		Stable:       isStable,
		NodeType:     mappedType,
		Label:        n.Label,
		ValueKind:    model.ControlValueNumber,
		DefaultValue: val,
		Constraint: model.ControlConstraint{
			Min:  minPtr,
			Max:  maxPtr,
			Step: stepPtr,
		},
	}
	if !p.registerControl(desc) {
		return false
	}
	out.Control = &desc
	return true
}

func (p *projector) projectChoiceControl(n *Node, out *model.ProjectedNode, mappedType model.ProjectedNodeType, stableID string, isStable bool, pathID string) bool {
	if len(n.Options) > p.lim.MaxOptionsPerControl {
		return p.fail(fmt.Sprintf("options_limit_exceeded:%d", p.lim.MaxOptionsPerControl))
	}
	out.Options = make([]model.ProjectedOption, 0, len(n.Options))
	allowedVals := make([]string, 0, len(n.Options))
	for _, opt := range n.Options {
		if !p.checkText("option_label", opt.Label) || !p.checkText("option_description", opt.Description) {
			return false
		}
		cv := toProjectedValue(opt.ChoiceValue())
		if cv.Kind == model.ProjectedValString {
			if !p.checkText("option_value", cv.Str) {
				return false
			}
		}
		out.Options = append(out.Options, model.ProjectedOption{
			Label:       opt.Label,
			Value:       cv,
			Description: opt.Description,
		})
		allowedVals = append(allowedVals, cv.Display)
	}

	defVal, _, ok := p.resolveProp(n.Value)
	if !ok {
		return false
	}
	valKind := model.ControlValueString
	if n.Multi {
		valKind = model.ControlValueStringList
		if defVal.Kind != model.ProjectedValList {
			defVal = model.ProjectedList()
		}
	} else if defVal.Kind == model.ProjectedValNull && len(out.Options) > 0 && n.Type == TypeChoice {
		defVal = out.Options[0].Value.Clone()
	}
	out.Value = &defVal

	desc := model.ControlDescriptor{
		ControlID:    stableID,
		EphemeralID:  "anon/" + pathID,
		Stable:       isStable,
		NodeType:     mappedType,
		Label:        n.Label,
		ValueKind:    valKind,
		DefaultValue: defVal,
		Constraint: model.ControlConstraint{
			Multi:         n.Multi,
			AllowCustom:   n.AllowCustom,
			AllowedValues: allowedVals,
		},
	}
	if !p.registerControl(desc) {
		return false
	}
	out.Control = &desc
	return true
}

func mapProjectedType(t Type) (model.ProjectedNodeType, bool) {
	switch t {
	case TypeStack:
		return model.ProjectedNodeStack, true
	case TypeRow:
		return model.ProjectedNodeRow, true
	case TypeTabs:
		return model.ProjectedNodeTabs, true
	case TypeText:
		return model.ProjectedNodeText, true
	case TypeCallout:
		return model.ProjectedNodeCallout, true
	case TypeBadge:
		return model.ProjectedNodeBadge, true
	case TypeMetric:
		return model.ProjectedNodeMetric, true
	case TypeProgress:
		return model.ProjectedNodeProgress, true
	case TypeTable:
		return model.ProjectedNodeTable, true
	case TypeSteps:
		return model.ProjectedNodeSteps, true
	case TypeSlider:
		return model.ProjectedNodeSlider, true
	case TypeNumber:
		return model.ProjectedNodeNumber, true
	case TypeChoice:
		return model.ProjectedNodeChoice, true
	case TypeToggle:
		return model.ProjectedNodeToggle, true
	case TypeInput:
		return model.ProjectedNodeInput, true
	case TypeOptions:
		return model.ProjectedNodeOptions, true
	case TypeSubmit:
		return model.ProjectedNodeSubmit, true
	case TypePlaceholder:
		return model.ProjectedNodePlaceholder, true
	default:
		// Image, Sources, Flow, Math, Map, Chart and unknown types are excluded
		// from the GV-01 restricted projection so no external URLs, local paths,
		// or unmodeled raw maps cross the boundary.
		return "", false
	}
}

func buildRedactedSummary(title string, root *model.ProjectedNode, controls []model.ControlDescriptor) string {
	var parts []string
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, t)
	}
	var walk func(n *model.ProjectedNode)
	walk = func(n *model.ProjectedNode) {
		if n == nil || len(parts) >= 8 {
			return
		}
		switch n.Type {
		case model.ProjectedNodeMetric:
			valText := "未知"
			if !n.Unknown && n.Value != nil && n.Value.Display != "" {
				valText = n.Value.Display + n.Unit
			}
			parts = append(parts, fmt.Sprintf("%s: %s", n.Label, valText))
		case model.ProjectedNodeTable:
			parts = append(parts, fmt.Sprintf("表格(%d列×%d行)", len(n.Columns), len(n.Rows)))
		case model.ProjectedNodeText, model.ProjectedNodeCallout:
			if strings.TrimSpace(n.Text) != "" && len(parts) < 4 {
				parts = append(parts, strings.TrimSpace(n.Text))
			}
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(root)
	if len(controls) > 0 {
		stableIDs := make([]string, 0, len(controls))
		for _, c := range controls {
			if c.Stable && c.ControlID != "" {
				stableIDs = append(stableIDs, c.ControlID)
			}
		}
		slices.Sort(stableIDs)
		if len(stableIDs) > 0 {
			parts = append(parts, "控件: "+strings.Join(stableIDs, ", "))
		}
	}
	return RedactSummary(strings.Join(parts, " · "), 320)
}
