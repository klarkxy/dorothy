package deepui

// Lowering turns the statement table into a Node tree, ported from
// dsh-deep-view's src/lang/lower.ts:
//  1. a component-call statement becomes a node; an input or answer component
//     without an explicit id takes the statement name;
//  2. a reference to a literal statement inlines the literal;
//  3. a formula statement the view reads becomes a `let` binding;
//  4. an expression in a property position becomes a formula;
//  5. a component is inlined once (reuse or a cycle is a problem); data (a
//     list, an object, a Series / Step / Col item) may be reused;
//  6. Edge(a, b) resolves its references to node ids;
//  7. an unresolved name is a problem, and its slot becomes a placeholder;
//  8. a statement nothing reaches is ignored.

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// MaxSourceBytes bounds the deepui-lang source Parse accepts.
const MaxSourceBytes = 256 << 10

// Parse turns deepui-lang source into a Doc. It never fails: source that is
// partial, cut mid-token, or reads names not yet written still yields the
// tree that resolves so far, with placeholders in the open slots.
func Parse(src string) *Doc {
	return ParseWithLimits(src, DefaultLimits())
}

// ParseWithLimits turns deepui-lang source into a Doc while enforcing bounded
// source size, statement count, tree depth, and node count limits (GV-01).
func ParseWithLimits(src string, lim Limits) *Doc {
	lim = lim.withDefaults()
	if len(src) > lim.MaxSourceBytes {
		return &Doc{Lets: map[string]string{}, DeclaredNames: map[*Node]string{}, Problems: []Problem{{1, fmt.Sprintf("source exceeds limit of %d bytes", lim.MaxSourceBytes)}}}
	}
	prog := parseProgram(src)
	if len(prog.stmts) > lim.MaxStatements {
		return &Doc{
			Lets:           map[string]string{},
			DeclaredNames:  map[*Node]string{},
			StatementCount: len(prog.stmts),
			Problems:       []Problem{{1, fmt.Sprintf("statement count %d exceeds limit of %d", len(prog.stmts), lim.MaxStatements)}},
			Dropped:        uniqueProblems(prog.dropped),
			Incomplete:     prog.incomplete,
		}
	}
	l := &lowerer{
		prog:          prog,
		lim:           lim,
		used:          map[string]bool{},
		referenced:    map[string]bool{},
		lets:          map[string]string{},
		declaredNames: map[*Node]string{},
	}
	l.bindings = l.collectBindings()
	doc := &Doc{
		Incomplete:     prog.incomplete,
		Title:          l.readTitle(),
		StatementCount: len(prog.stmts),
		DeclaredNames:  l.declaredNames,
	}
	if root := prog.stmts["root"]; root != nil && l.claim("root", root.line) {
		mark := len(l.unresolved)
		r := l.lowerNode(root.e, root.line, "root")
		l.release("root")
		if r.ok {
			doc.Root = r.v.(*Node)
		} else if r.hole {
			doc.Root = placeholder(r.expect, l.unresolved[mark:])
		}
	}
	doc.Lets = l.lets
	for name, text := range l.collectLets() {
		doc.Lets[name] = text
	}
	doc.Problems = uniqueProblems(l.problems)
	doc.Dropped = uniqueProblems(prog.dropped)
	doc.Unresolved = unique(l.unresolved)
	if l.limitExceeded {
		doc.Root = nil
	}
	return doc
}

func uniqueProblems(list []Problem) []Problem {
	seen := map[Problem]bool{}
	out := []Problem{}
	for _, p := range list {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b Problem) int { return cmp.Compare(a.Line, b.Line) })
	return out
}

func unique(names []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func placeholder(expect Type, awaiting []string) *Node {
	return &Node{Type: TypePlaceholder, Placeholder: &Placeholder{Expect: expect, Awaiting: unique(awaiting)}}
}

// formula marks a computed value inside the generic lowered values.
type formula string

// res is the outcome of lowering one expression. A failed res with hole set
// failed only because a name is not written yet, so its slot can hold a
// placeholder; expect is the component that will fill it, when known.
type res struct {
	v      any
	ok     bool
	hole   bool
	expect Type
}

func okRes(v any) res { return res{v: v, ok: true} }

type termKind uint8

const (
	kLiteral termKind = iota
	kComponent
	kItem
	kFormula
	kCollection
)

type lowerer struct {
	prog          *program
	lim           Limits
	problems      []Problem
	unresolved    []string
	used          map[string]bool // components already inlined
	stack         []string        // statements being inlined, for cycle detection
	referenced    map[string]bool // formula statements an emitted formula reads
	bindings      map[string]bool // input ids and math point names a formula may read
	lets          map[string]string
	declaredNames map[*Node]string
	treeDepth     int
	nodeCount     int
	limitExceeded bool
}

func (l *lowerer) problem(line int, format string, args ...any) {
	l.problems = append(l.problems, Problem{line, fmt.Sprintf(format, args...)})
}

func (l *lowerer) unresolvedRef(name string, line int) res {
	l.unresolved = append(l.unresolved, name)
	l.problem(line, "unknown name %s", name)
	return res{hole: true}
}

func (l *lowerer) enter(id string, line int) bool {
	if contains(l.stack, id) {
		l.problem(line, "%q refers to itself", id)
		return false
	}
	l.stack = append(l.stack, id)
	return true
}

// claim enters a component, which may be inlined only once.
func (l *lowerer) claim(id string, line int) bool {
	if !contains(l.stack, id) && l.used[id] {
		l.problem(line, "%q is used more than once", id)
		return false
	}
	if !l.enter(id, line) {
		return false
	}
	l.used[id] = true
	return true
}

func (l *lowerer) release(id string) {
	for i := len(l.stack) - 1; i >= 0; i-- {
		if l.stack[i] == id {
			l.stack = append(l.stack[:i], l.stack[i+1:]...)
			return
		}
	}
}

// resolveTerminal follows `name = other` aliases to the statement holding the value.
func (l *lowerer) resolveTerminal(name string, line int) *stmt {
	seen := map[string]bool{}
	for current := name; ; {
		s := l.prog.stmts[current]
		if s == nil {
			return nil
		}
		if s.e.kind != eRef {
			return s
		}
		if seen[current] {
			l.problem(line, "%q refers to itself", name)
			return nil
		}
		seen[current] = true
		current = s.e.name
	}
}

func walk(e *expr, visit func(*expr)) {
	visit(e)
	for _, a := range e.args {
		walk(a, visit)
	}
}

func mapExpr(e *expr, fn func(*expr) *expr) *expr {
	m := fn(e)
	if len(m.args) == 0 {
		return m
	}
	copied := *m
	copied.args = make([]*expr, len(m.args))
	for i, a := range m.args {
		copied.args[i] = mapExpr(a, fn)
	}
	return &copied
}

func literalValue(e *expr, depth int) (any, bool) {
	if depth > maxDepth {
		return nil, false
	}
	switch e.kind {
	case eStr:
		return e.str, true
	case eNum:
		return e.num, true
	case eBool:
		return e.b, true
	case eNull:
		return nil, true
	case eArr:
		out := make([]any, 0, len(e.args))
		for _, a := range e.args {
			v, ok := literalValue(a, depth+1)
			if !ok {
				return nil, false
			}
			out = append(out, v)
		}
		return out, true
	case eObj:
		out := make(map[string]any, len(e.args))
		for i, a := range e.args {
			v, ok := literalValue(a, depth+1)
			if !ok {
				return nil, false
			}
			out[e.keys[i]] = v
		}
		return out, true
	}
	return nil, false
}

// follow walks references from e until it reaches a node of kind want.
func (l *lowerer) follow(e *expr, want exprKind) *expr {
	seen := map[string]bool{}
	for e.kind != want {
		if e.kind != eRef || seen[e.name] || l.prog.stmts[e.name] == nil {
			return nil
		}
		seen[e.name] = true
		e = l.prog.stmts[e.name].e
	}
	return e
}

// literalOf is the literal e stands for, following references.
func (l *lowerer) literalOf(e *expr) (any, bool) {
	seen := map[string]bool{}
	for {
		if v, ok := literalValue(e, 0); ok {
			return v, true
		}
		if e.kind != eRef || seen[e.name] || l.prog.stmts[e.name] == nil {
			return nil, false
		}
		seen[e.name] = true
		e = l.prog.stmts[e.name].e
	}
}

func classify(e *expr) termKind {
	if _, ok := literalValue(e, 0); ok {
		return kLiteral
	}
	switch e.kind {
	case eComp:
		if _, ok := items[e.name]; ok {
			return kItem
		}
		return kComponent // an unknown name stays a component so the caller reports it
	case eCall, eBin, eUnary, eTernary:
		return kFormula
	}
	return kCollection
}

// splitArgs separates positional arguments from a trailing props object (a
// literal, or a reference to one).
func (l *lowerer) splitArgs(args []*expr) (pos []*expr, keys []string, vals []*expr) {
	if len(args) > 0 {
		if obj := l.follow(args[len(args)-1], eObj); obj != nil {
			return args[:len(args)-1], obj.keys, obj.args
		}
	}
	return args, nil, nil
}

func (l *lowerer) namedArg(call *expr, key string) *expr {
	_, keys, vals := l.splitArgs(call.args)
	for i, k := range keys {
		if k == key {
			return vals[i]
		}
	}
	return nil
}

func (l *lowerer) literalString(e *expr) string {
	if e == nil {
		return ""
	}
	v, _ := l.literalOf(e)
	s, _ := v.(string)
	return s
}

func (l *lowerer) explicitID(call *expr) string { return l.literalString(l.namedArg(call, "id")) }

func (l *lowerer) chartKind(call *expr) string {
	kind := l.namedArg(call, "kind")
	if pos, _, _ := l.splitArgs(call.args); kind == nil && len(pos) > 0 {
		kind = pos[0]
	}
	return strings.ToLower(strings.TrimSpace(l.literalString(kind)))
}

// isIDComponent: inputs, answers and scatter charts publish a value under
// their id, so their statement name becomes the id.
func (l *lowerer) isIDComponent(call *expr) bool {
	sp, ok := components[call.name]
	return ok && (sp.bound || sp.typ == TypeChart && l.chartKind(call) == "scatter")
}

func (l *lowerer) mathPointIDs(call *expr) []string {
	points := l.namedArg(call, "mathPoints")
	if points == nil {
		return nil
	}
	arr := l.follow(points, eArr)
	if arr == nil {
		return nil
	}
	var ids []string
	for _, el := range arr.args {
		if obj := l.follow(el, eObj); obj != nil {
			for i, k := range obj.keys {
				if id := l.literalString(obj.args[i]); k == "id" && id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

// collectBindings lists names a formula may read without a statement of their own.
func (l *lowerer) collectBindings() map[string]bool {
	names := map[string]bool{}
	for _, s := range l.prog.stmts {
		walk(s.e, func(n *expr) {
			sp, ok := components[n.name]
			if n.kind != eComp || !ok {
				return
			}
			if l.isIDComponent(n) {
				if id := l.explicitID(n); id != "" {
					names[id] = true
				}
				if n == s.e {
					names[s.id] = true
				}
			}
			if sp.typ == TypeMath {
				for _, p := range l.mathPointIDs(n) {
					names[p+"X"] = true
					names[p+"Y"] = true
				}
			}
		})
	}
	return names
}

// substituteRef replaces a reference with the literal it stands for, or with
// its canonical name.
func (l *lowerer) substituteRef(e *expr, line int) *expr {
	if e.kind != eRef {
		return e
	}
	t := l.resolveTerminal(e.name, line)
	if t == nil {
		return e
	}
	switch classify(t.e) {
	case kLiteral:
		return t.e
	case kComponent:
		if id := l.explicitID(t.e); id != "" && l.isIDComponent(t.e) {
			return &expr{kind: eRef, name: id}
		}
	}
	return &expr{kind: eRef, name: t.id}
}

// formulaText is the formula source for an expression.
func (l *lowerer) formulaText(e *expr, line int) (string, bool) {
	sub := mapExpr(e, func(n *expr) *expr { return l.substituteRef(n, line) })
	var names []string
	bad := ""
	walk(sub, func(n *expr) {
		if n.kind == eRef {
			names = append(names, n.name)
		} else if _, known := functions[n.name]; n.kind == eCall && !known && bad == "" {
			bad = fmt.Sprintf("unknown function %q", n.name)
		}
	})
	if bad != "" {
		l.problem(line, "%s", bad)
		return "", false
	}
	for _, name := range unique(names) {
		if l.bindings[name] {
			continue
		}
		s := l.prog.stmts[name]
		if s != nil && s.e.kind != eRef && classify(s.e) == kFormula {
			l.referenced[name] = true
			continue
		}
		if _, ok := constants[name]; ok {
			continue
		}
		if s != nil {
			l.problem(line, "%q is not a value a formula can read", name)
			return "", false
		}
		l.unresolvedRef(name, line)
		return "", false
	}
	text, ok := printFormula(sub)
	if !ok {
		l.problem(line, "this expression cannot be a formula")
	}
	return text, ok
}

func (l *lowerer) notScalar(line int) res {
	l.problem(line, "expected a literal value here")
	return res{}
}
