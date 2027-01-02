package deepui

import (
	"fmt"
	"slices"
)

func (l *lowerer) lowerItems(itemName string, e *expr, line int, valueKey string) res {
	els, ok := l.arraySource(e, line)
	if !ok {
		return res{}
	}
	out := []any{}
	for i, el := range els {
		if r := l.lowerItemElement(itemName, el, line, i, valueKey); r.ok {
			out = append(out, r.v)
		}
	}
	return okRes(out)
}

func (l *lowerer) lowerItemElement(itemName string, el *expr, line, index int, valueKey string) res {
	switch el.kind {
	case eComp:
		if el.name != itemName {
			l.problem(line, "expected %s() here", itemName)
			return res{}
		}
		return l.lowerItem(itemName, el, line, "", valueKey)
	case eObj:
		out := map[string]any{}
		for i, key := range el.keys {
			var r res
			if key == "id" {
				r = l.lowerProp("", "id", el.args[i], line)
			} else {
				r = l.lowerValue(el.args[i], line, false, false)
			}
			if r.ok {
				out[key] = r.v
			}
		}
		return okRes(out)
	case eStr:
		if itemName == "Col" {
			return okRes(map[string]any{"key": fmt.Sprintf("c%d", index), "label": el.str})
		}
		if itemName == "Option" {
			return okRes(el.str)
		}
	case eRef:
		t := l.resolveTerminal(el.name, line)
		if t == nil {
			return l.unresolvedRef(el.name, line)
		}
		switch classify(t.e) {
		case kLiteral:
			v, _ := literalValue(t.e, 0)
			return okRes(v)
		case kItem:
			if t.e.name != itemName {
				l.problem(line, "expected %s() here", itemName)
				return res{}
			}
			// A node carries an id, so it may appear once; other items are data.
			enter := l.enter
			if itemName == "Node" {
				enter = l.claim
			}
			if !enter(t.id, line) {
				return res{}
			}
			r := l.lowerItem(itemName, t.e, t.line, t.id, valueKey)
			l.release(t.id)
			return r
		}
		l.problem(line, "expected %s() where %q is used", itemName, el.name)
		return res{}
	}
	return l.lowerValue(el, line, false, false)
}

func (l *lowerer) lowerItem(itemName string, call *expr, line int, self, valueKey string) res {
	params := items[itemName]
	pos, keys, vals := l.splitArgs(call.args)
	if len(pos) > len(params) {
		l.problem(line, "%s() takes at most %d argument%s; got %d", itemName, len(params), plural(len(params)), len(pos))
		return res{}
	}
	item := map[string]any{}
	read := func(key string, arg *expr) {
		var r res
		switch key {
		case "source", "target":
			r = l.lowerNodeID(arg, line)
		case "id":
			r = l.lowerProp("", "id", arg, line)
		default:
			r = l.lowerValue(arg, line, false, false)
		}
		if key == "value" && valueKey != "" {
			key = valueKey
		}
		if r.ok {
			item[key] = r.v
		}
	}
	for i, arg := range pos {
		read(params[i], arg)
	}
	for i, key := range keys {
		read(key, vals[i])
	}
	if itemName == "Node" {
		if _, has := item["id"]; !has && self != "" {
			item["id"] = self
		}
		if _, has := item["id"]; !has {
			l.problem(line, `Node() needs an id: name the statement or pass { id: "..." }`)
			return res{}
		}
	}
	return okRes(item)
}

// lowerNodeID resolves an Edge end or a group member to the node id it names.
func (l *lowerer) lowerNodeID(e *expr, line int) res {
	switch e.kind {
	case eStr:
		return okRes(e.str)
	case eRef:
		t := l.resolveTerminal(e.name, line)
		if t == nil {
			return l.unresolvedRef(e.name, line)
		}
		switch classify(t.e) {
		case kLiteral:
			if t.e.kind == eStr {
				return okRes(t.e.str)
			}
		case kItem, kComponent:
			if id := l.explicitID(t.e); id != "" {
				return okRes(id)
			}
			return okRes(t.id)
		}
		l.problem(line, "%q is not a node name", e.name)
		return res{}
	}
	l.problem(line, "expected a node name")
	return res{}
}

func (l *lowerer) lowerRows(e *expr, line int) res {
	els, ok := l.arraySource(e, line)
	if !ok {
		return res{}
	}
	rows := [][]any{}
	for _, row := range els {
		if row.kind == eArr {
			rows = append(rows, l.cells(row.args, line))
			continue
		}
		if row.kind == eRef {
			t := l.resolveTerminal(row.name, line)
			if t == nil {
				l.unresolvedRef(row.name, line)
				continue
			}
			if t.e.kind == eArr {
				if l.enter(t.id, line) {
					rows = append(rows, l.cells(t.e.args, t.line))
					l.release(t.id)
				}
				continue
			}
		}
		l.problem(line, "expected a row of cells")
	}
	return okRes(rows)
}

func (l *lowerer) cells(cells []*expr, line int) []any {
	out := []any{}
	for _, c := range cells {
		if r := l.lowerValue(c, line, false, false); r.ok {
			out = append(out, r.v)
		}
	}
	return out
}

// lowerLetProp reads `{ let: { name: formula } }` into the document lets.
func (l *lowerer) lowerLetProp(e *expr, line int) res {
	if e.kind != eObj {
		l.problem(line, "let expects an object of names to formulas")
		return res{}
	}
	for i, name := range e.keys {
		if e.args[i].kind == eStr {
			l.lets[name] = e.args[i].str
			l.recordFormulaRefs(e.args[i].str)
		} else if text, ok := l.formulaText(e.args[i], line); ok {
			l.lets[name] = text
		}
	}
	return okRes(nil)
}

// recordFormulaRefs keeps the let statements a formula string reads.
func (l *lowerer) recordFormulaRefs(source string) {
	for _, name := range formulaNames(source) {
		if l.prog.stmts[name] != nil {
			l.referenced[name] = true
		}
	}
}

func (l *lowerer) recordCurveRefs(v any) {
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	for _, item := range list {
		curve, _ := item.(map[string]any)
		if s, ok := curve["expression"].(string); ok {
			l.recordFormulaRefs(s)
		}
		if p, ok := curve["parametric"].(map[string]any); ok {
			for _, k := range []string{"x", "y"} {
				if s, ok := p[k].(string); ok {
					l.recordFormulaRefs(s)
				}
			}
		}
	}
}

func (l *lowerer) readTitle() string {
	s := l.prog.stmts["title"]
	if s == nil {
		return ""
	}
	t := s
	if s.e.kind == eRef {
		t = l.resolveTerminal(s.e.name, s.line)
	}
	if t != nil && t.e.kind == eStr {
		return t.e.str
	}
	l.problem(s.line, "title must be a string")
	return ""
}

// collectLets turns every formula statement a formula reads, directly or
// through another let, into a let binding.
func (l *lowerer) collectLets() map[string]string {
	lets := map[string]string{}
	seen := map[string]bool{}
	for {
		var next []string
		for name := range l.referenced {
			if !seen[name] {
				next = append(next, name)
			}
		}
		if len(next) == 0 {
			return lets
		}
		slices.Sort(next)
		for _, name := range next {
			seen[name] = true
			s := l.prog.stmts[name]
			if s == nil || s.e.kind == eRef || classify(s.e) != kFormula {
				continue
			}
			if text, ok := l.formulaText(s.e, s.line); ok {
				lets[name] = text
			}
		}
	}
}
