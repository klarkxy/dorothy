package deepui

// lowerValue lowers a property value: a literal, a formula, a list or object
// of them, or a badge. itemIDs reads an item reference as its node id.
func (l *lowerer) lowerValue(e *expr, line int, scalarOnly, itemIDs bool) res {
	if v, ok := literalValue(e, 0); ok {
		return okRes(v)
	}
	switch e.kind {
	case eRef:
		return l.lowerRefValue(e, line, scalarOnly, itemIDs)
	case eArr:
		out := []any{}
		for _, a := range e.args {
			if r := l.lowerValue(a, line, scalarOnly, itemIDs); r.ok {
				out = append(out, r.v)
			}
		}
		return okRes(out)
	case eObj:
		out := map[string]any{}
		for i, a := range e.args {
			if r := l.lowerValue(a, line, scalarOnly, itemIDs); r.ok {
				out[e.keys[i]] = r.v
			}
		}
		return okRes(out)
	case eComp:
		// A badge may stand in a value position (a table cell).
		if components[e.name].typ == TypeBadge {
			if scalarOnly {
				return l.notScalar(line)
			}
			return l.lowerComponent(e, line, "")
		}
		l.problem(line, "a component cannot be used as a value")
		return res{}
	case eCall, eBin, eUnary, eTernary:
		if scalarOnly {
			return l.notScalar(line)
		}
		if text, ok := l.formulaText(e, line); ok {
			return okRes(formula(text))
		}
		return res{}
	}
	l.problem(line, "expected a value")
	return res{}
}

func (l *lowerer) lowerRefValue(e *expr, line int, scalarOnly, itemIDs bool) res {
	t := l.resolveTerminal(e.name, line)
	if t == nil {
		// An input id, a math point or a constant reads as a formula.
		if _, constant := constants[e.name]; l.bindings[e.name] || constant {
			if scalarOnly {
				return l.notScalar(line)
			}
			return okRes(formula(e.name))
		}
		return l.unresolvedRef(e.name, line)
	}
	switch classify(t.e) {
	case kLiteral:
		v, _ := literalValue(t.e, 0)
		return okRes(v)
	case kFormula:
		l.referenced[t.id] = true
		if scalarOnly {
			return l.notScalar(line)
		}
		return okRes(formula(t.id))
	case kComponent:
		if l.isIDComponent(t.e) {
			if scalarOnly {
				return l.notScalar(line)
			}
			if id := l.explicitID(t.e); id != "" {
				return okRes(formula(id))
			}
			return okRes(formula(t.id))
		}
		if components[t.e.name].typ == TypeBadge {
			if scalarOnly {
				return l.notScalar(line)
			}
			if !l.claim(t.id, line) {
				return res{}
			}
			r := l.lowerComponent(t.e, t.line, t.id)
			l.release(t.id)
			return r
		}
		l.problem(line, "%q is a component; it cannot be used as a value", e.name)
		return res{}
	case kItem:
		if itemIDs {
			return l.lowerNodeID(e, line)
		}
		l.problem(line, "%q is an item; it belongs in a list", e.name)
		return res{}
	}
	if !l.enter(t.id, line) {
		return res{}
	}
	r := l.lowerValue(t.e, t.line, scalarOnly, itemIDs)
	l.release(t.id)
	return r
}

// arraySource is the elements of a list property, following a reference to a
// list statement. A reference to one component or item is a one-element list.
func (l *lowerer) arraySource(e *expr, line int) ([]*expr, bool) {
	if e.kind == eArr {
		return e.args, true
	}
	if e.kind != eRef {
		return []*expr{e}, true
	}
	t := l.resolveTerminal(e.name, line)
	if t == nil {
		l.unresolvedRef(e.name, line)
		return nil, false
	}
	switch classify(t.e) {
	case kComponent, kItem:
		return []*expr{e}, true
	case kLiteral:
		return l.arraySource(t.e, t.line)
	case kCollection:
		if !l.enter(t.id, line) {
			return nil, false
		}
		els, ok := l.arraySource(t.e, t.line)
		l.release(t.id)
		return els, ok
	}
	l.problem(line, "%q is not a list", e.name)
	return nil, false
}

// lowerNode lowers a component in a child or root position.
func (l *lowerer) lowerNode(e *expr, line int, self string) res {
	switch e.kind {
	case eComp:
		return l.lowerComponent(e, line, self)
	case eRef:
		t := l.resolveTerminal(e.name, line)
		if t == nil {
			return l.unresolvedRef(e.name, line)
		}
		if classify(t.e) != kComponent {
			l.problem(line, "%q is not a component", e.name)
			return res{}
		}
		if !l.claim(t.id, line) {
			return res{}
		}
		r := l.lowerComponent(t.e, t.line, t.id)
		l.release(t.id)
		return r
	}
	l.problem(line, "expected a component")
	return res{}
}

func (l *lowerer) lowerComponent(call *expr, line int, self string) res {
	if l.limitExceeded {
		return res{}
	}
	l.treeDepth++
	defer func() { l.treeDepth-- }()
	if l.lim.MaxTreeDepth > 0 && l.treeDepth > l.lim.MaxTreeDepth {
		l.limitExceeded = true
		l.problem(line, "tree depth exceeds limit of %d", l.lim.MaxTreeDepth)
		return res{}
	}
	l.nodeCount++
	if l.lim.MaxNodeCount > 0 && l.nodeCount > l.lim.MaxNodeCount {
		l.limitExceeded = true
		l.problem(line, "node count exceeds limit of %d", l.lim.MaxNodeCount)
		return res{}
	}
	sp, ok := components[call.name]
	if !ok {
		if _, item := items[call.name]; item {
			l.problem(line, "%s() is an item, not a component", call.name)
		} else {
			l.problem(line, "unknown component %s", call.name)
		}
		return res{}
	}
	pos, keys, vals := l.splitArgs(call.args)
	if len(pos) > len(sp.params) {
		l.problem(line, "%s() takes at most %d argument%s; got %d", call.name, len(sp.params), plural(len(sp.params)), len(pos))
		return res{}
	}
	node := &Node{Type: sp.typ}
	scatter := sp.typ == TypeChart && l.chartKind(call) == "scatter"
	pending := false
	read := func(key string, arg *expr) {
		if l.limitExceeded {
			return
		}
		if !contains(sp.props, key) {
			l.problem(line, "%s() has no property %q", call.name, key)
			return
		}
		mark := len(l.unresolved)
		r := l.lowerProp(sp.typ, key, arg, line)
		// A required property still waiting for a name leaves the component
		// unable to render, so one placeholder takes its slot. A layout keeps a
		// placeholder per unfilled child instead, unless every child is one.
		required := contains(sp.required, key) || scatter && (key == "data" || key == "xKey" || key == "yKey")
		if len(l.unresolved) > mark && required && (!r.ok || key != "children") {
			pending = true
			return
		}
		if r.ok {
			l.setField(node, key, r.v, line)
		}
	}
	for i, arg := range pos {
		read(sp.params[i], arg)
	}
	for i, key := range keys {
		read(key, vals[i])
	}
	if l.limitExceeded {
		return res{}
	}
	if pending {
		return res{hole: true, expect: sp.typ}
	}
	if self != "" {
		if l.declaredNames != nil {
			l.declaredNames[node] = self
		}
		if node.ID == "" && l.isIDComponent(call) {
			node.ID = self
		}
	}
	return okRes(node)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (l *lowerer) lowerProp(typ Type, key string, e *expr, line int) res {
	switch key {
	case "children":
		min := 1
		if typ == TypeTabs {
			min = 2
		}
		return l.lowerChildren(e, line, min)
	case "rows":
		return l.lowerRows(e, line)
	case "items":
		if typ == TypeSources {
			return l.lowerItems("Source", e, line, "")
		}
		return l.lowerItems("Step", e, line, "")
	case "nodes":
		return l.lowerItems("Node", e, line, "")
	case "edges":
		return l.lowerItems("Edge", e, line, "")
	case "columns":
		return l.lowerItems("Col", e, line, "")
	case "series":
		return l.lowerItems("Series", e, line, "")
	case "options":
		if typ == TypeOptions {
			return l.lowerItems("Option", e, line, "description")
		}
		return l.lowerItems("Option", e, line, "")
	case "groups":
		// A flow group names its member nodes the way an Edge does.
		return l.lowerValue(e, line, false, typ == TypeFlow)
	case "curves":
		r := l.lowerValue(e, line, false, false)
		if r.ok {
			l.recordCurveRefs(r.v)
		}
		return r
	case "categories":
		els, ok := l.arraySource(e, line)
		if !ok {
			return res{}
		}
		out := []any{}
		for _, el := range els {
			if r := l.lowerValue(el, line, true, false); r.ok {
				out = append(out, r.v)
			}
		}
		return okRes(out)
	case "let":
		return l.lowerLetProp(e, line)
	case "id":
		if id := l.literalString(e); id != "" {
			return okRes(id)
		}
		l.problem(line, "id must be a string")
		return res{}
	}
	return l.lowerValue(e, line, false, false)
}

func (l *lowerer) lowerChildren(e *expr, line int, min int) res {
	els, ok := l.arraySource(e, line)
	if !ok {
		return res{}
	}
	var children []*Node
	l.pushChildren(els, line, &children)
	resolved := 0
	for _, c := range children {
		if c.Type != TypePlaceholder {
			resolved++
		}
	}
	// A layout whose children are all still placeholders (or a Tabs with fewer
	// than two real panels) is one placeholder itself.
	if resolved < len(children) && resolved < min {
		return res{hole: true}
	}
	return okRes(children)
}

// pushChildren flattens one level of nested lists into out; an unwritten slot
// keeps its place as a placeholder.
func (l *lowerer) pushChildren(els []*expr, line int, out *[]*Node) {
	for _, el := range els {
		if el.kind == eArr {
			l.pushChildren(el.args, line, out)
			continue
		}
		mark := len(l.unresolved)
		r := l.lowerNode(el, line, "")
		if r.ok {
			*out = append(*out, r.v.(*Node))
		} else if r.hole {
			*out = append(*out, placeholder(r.expect, l.unresolved[mark:]))
		}
	}
}
