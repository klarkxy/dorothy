package deepui

// The formula language of a deepui view, ported from dsh-deep-view's
// src/core/formula.js: a bounded interpreter with no property access,
// assignment or loops. Formulas share the deepui-lang lexer and expression
// parser; only calls, operators, literals and names are allowed.

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Env is what a formula reads: input values by id, and `let` formulas worked
// out on demand.
type Env struct {
	Values map[string]Value
	Lets   map[string]string
}

var constants = map[string]float64{"PI": math.Pi, "pi": math.Pi, "E": math.E}

type function struct {
	min, max int // max < 0: no upper bound
	run      func(args []Value) (Value, error)
}

var functions map[string]function

func init() {
	unary := func(f func(float64) float64) function {
		return function{1, 1, func(a []Value) (Value, error) {
			x, err := toNum(a[0])
			return NumberValue(f(x)), err
		}}
	}
	withDigits := func(f func(x float64, digits int) Value) function {
		return function{1, 2, func(a []Value) (Value, error) {
			x, err := toNum(a[0])
			if err != nil {
				return Value{}, err
			}
			digits := 0
			if len(a) == 2 {
				d, err := toNum(a[1])
				if err != nil || d != math.Trunc(d) || d < 0 || d > 10 {
					return Value{}, errors.New("digits must be a whole number from 0 to 10")
				}
				digits = int(d)
			}
			return f(x, digits), nil
		}}
	}
	extreme := func(pick func(a, b float64) float64) function {
		return function{1, -1, func(a []Value) (Value, error) {
			best := math.NaN()
			for i, v := range a {
				x, err := toNum(v)
				if err != nil {
					return Value{}, err
				}
				if i == 0 {
					best = x
				} else {
					best = pick(best, x)
				}
			}
			return NumberValue(best), nil
		}}
	}
	mean := function{1, 1, func(a []Value) (Value, error) {
		xs, err := numbers(a[0])
		if err != nil || len(xs) == 0 {
			return NumberValue(0), err
		}
		return NumberValue(sum(xs) / float64(len(xs))), nil
	}}
	functions = map[string]function{
		"min":   extreme(math.Min),
		"max":   extreme(math.Max),
		"abs":   unary(math.Abs),
		"floor": unary(math.Floor),
		"ceil":  unary(math.Ceil),
		"sqrt":  unary(math.Sqrt),
		"sin":   unary(math.Sin),
		"cos":   unary(math.Cos),
		"tan":   unary(math.Tan),
		"exp":   unary(math.Exp),
		"ln":    unary(math.Log),
		"log":   unary(math.Log10),
		"log2":  unary(math.Log2),
		"pow": {2, 2, func(a []Value) (Value, error) {
			x, err := toNum(a[0])
			if err != nil {
				return Value{}, err
			}
			y, err := toNum(a[1])
			return NumberValue(math.Pow(x, y)), err
		}},
		"clamp": {3, 3, func(a []Value) (Value, error) {
			var xs [3]float64
			for i := range xs {
				x, err := toNum(a[i])
				if err != nil {
					return Value{}, err
				}
				xs[i] = x
			}
			return NumberValue(math.Min(math.Max(xs[0], xs[1]), xs[2])), nil
		}},
		"round": withDigits(func(x float64, d int) Value { return NumberValue(roundTo(x, d)) }),
		"fixed": withDigits(func(x float64, d int) Value {
			return StringValue(strconv.FormatFloat(roundTo(x, d), 'f', d, 64))
		}),
		"format":  withDigits(func(x float64, d int) Value { return StringValue(grouped(x, d)) }),
		"percent": withDigits(func(x float64, d int) Value { return StringValue(grouped(x*100, d) + "%") }),
		"sum": {1, 1, func(a []Value) (Value, error) {
			xs, err := numbers(a[0])
			return NumberValue(sum(xs)), err
		}},
		"mean": mean,
		"avg":  mean,
		"count": {1, 1, func(a []Value) (Value, error) {
			switch v := a[0]; {
			case v.Kind == ValList:
				return NumberValue(float64(len(v.List))), nil
			case v.Kind == ValNull || v.Kind == ValString && v.Str == "":
				return NumberValue(0), nil
			}
			return NumberValue(1), nil
		}},
		"length": {1, 1, func(a []Value) (Value, error) {
			switch v := a[0]; v.Kind {
			case ValString:
				return NumberValue(float64(utf8.RuneCountInString(v.Str))), nil
			case ValList:
				return NumberValue(float64(len(v.List))), nil
			case ValNull:
				return NumberValue(0), nil
			}
			return Value{}, errors.New("expected text, a list or an object")
		}},
		"join": {1, 2, func(a []Value) (Value, error) {
			sep := ", "
			if len(a) == 2 {
				sep = a[1].String()
			}
			if a[0].Kind != ValList {
				return StringValue(a[0].String()), nil
			}
			parts := make([]string, len(a[0].List))
			for i, v := range a[0].List {
				parts[i] = v.String()
			}
			return StringValue(strings.Join(parts, sep)), nil
		}},
		// A list holds the value; text holds it as a substring.
		"contains": {2, 2, func(a []Value) (Value, error) {
			if a[0].Kind == ValList {
				for _, v := range a[0].List {
					if strictEqual(v, a[1]) {
						return BoolValue(true), nil
					}
				}
				return BoolValue(false), nil
			}
			ok := a[0].Kind == ValString && a[1].Kind == ValString && a[1].Str != "" && strings.Contains(a[0].Str, a[1].Str)
			return BoolValue(ok), nil
		}},
	}
}

func toNum(v Value) (float64, error) {
	switch v.Kind {
	case ValNumber:
		return v.Num, nil
	case ValBool:
		if v.Bool {
			return 1, nil
		}
		return 0, nil
	case ValString:
		if s := strings.TrimSpace(v.Str); s != "" {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return f, nil
			}
		}
		return 0, fmt.Errorf("%q is not a number", v.Str)
	}
	return 0, fmt.Errorf("%s is not a number", v.String())
}

func numbers(v Value) ([]float64, error) {
	if v.Kind != ValList {
		return nil, errors.New("expected a list of numbers")
	}
	if len(v.List) > 1000 {
		return nil, errors.New("list exceeds the limit of 1000")
	}
	out := make([]float64, len(v.List))
	for i, item := range v.List {
		x, err := toNum(item)
		if err != nil {
			return nil, err
		}
		out[i] = x
	}
	return out, nil
}

func sum(xs []float64) float64 {
	total := 0.0
	for _, x := range xs {
		total += x
	}
	return total
}

// roundTo rounds half up like JavaScript's Math.round.
func roundTo(x float64, digits int) float64 {
	scale := math.Pow(10, float64(digits))
	return math.Floor(x*scale+0.5) / scale
}

// grouped formats with thousands separators: 1234.5 -> "1,234.5".
func grouped(x float64, digits int) string {
	if math.IsInf(x, 0) || math.IsNaN(x) {
		return formatNumber(x)
	}
	text := strconv.FormatFloat(math.Abs(roundTo(x, digits)), 'f', digits, 64)
	whole, part, _ := strings.Cut(text, ".")
	sign := ""
	if x < 0 && strings.Trim(whole+part, "0") != "" {
		sign = "-"
	}
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if part != "" {
		return sign + b.String() + "." + part
	}
	return sign + b.String()
}

// compileFormula parses formula source and checks it holds only what a
// formula may: literals, names, operators and known functions.
func compileFormula(source string) (*expr, error) {
	toks := tokenize(source)
	toks = toks[:len(toks)-1] // EOF
	for _, t := range toks {
		if t.kind == tNewline {
			return nil, errors.New("a formula is one line")
		}
	}
	if len(toks) == 0 {
		return nil, errors.New("the formula is empty")
	}
	e, problem := parseExpression(toks)
	if problem != "" {
		return nil, errors.New(problem)
	}
	if err := checkFormula(e); err != nil {
		return nil, err
	}
	return e, nil
}

func checkFormula(e *expr) error {
	switch e.kind {
	case eComp:
		return fmt.Errorf("component %s cannot be part of a formula", e.name)
	case eArr, eObj:
		return errors.New("a list or an object cannot be part of a formula")
	case eCall:
		fn, ok := functions[e.name]
		if !ok {
			return fmt.Errorf("unknown function %q; allowed: %s", e.name, strings.Join(functionNames(), ", "))
		}
		if len(e.args) < fn.min || fn.max >= 0 && len(e.args) > fn.max {
			return fmt.Errorf("%s() takes %s; got %d", e.name, arity(fn), len(e.args))
		}
	}
	for _, a := range e.args {
		if err := checkFormula(a); err != nil {
			return err
		}
	}
	return nil
}

func arity(fn function) string {
	switch {
	case fn.max < 0:
		return fmt.Sprintf("at least %d arguments", fn.min)
	case fn.min == fn.max && fn.min == 1:
		return "1 argument"
	case fn.min == fn.max:
		return fmt.Sprintf("%d arguments", fn.min)
	}
	return fmt.Sprintf("%d or %d arguments", fn.min, fn.max)
}

func functionNames() []string {
	names := make([]string, 0, len(functions))
	for name := range functions {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// formulaNames lists the names a formula reads, or nil when it does not parse.
func formulaNames(source string) []string {
	e, err := compileFormula(source)
	if err != nil {
		return nil
	}
	var names []string
	walk(e, func(n *expr) {
		if n.kind == eRef {
			names = append(names, n.name)
		}
	})
	return names
}

// Eval works a formula out against env. A name resolves to an input value,
// then to a `let` formula, then to the constants PI, pi and E.
func Eval(formula string, env Env) (Value, error) {
	v, _, err := EvalWithLimits(formula, env, DefaultMaxFormulaEvalSteps)
	return v, err
}

// EvalWithLimits evaluates a formula against env while strictly bounding the
// total evaluation steps (AST nodes + let expansions) and chained let depth.
func EvalWithLimits(formula string, env Env, maxSteps int) (Value, int, error) {
	if maxSteps <= 0 {
		maxSteps = DefaultMaxFormulaEvalSteps
	}
	e, err := compileFormula(formula)
	if err != nil {
		return Value{}, 0, err
	}
	s := &scope{
		env:      env,
		done:     map[string]Value{},
		busy:     map[string]bool{},
		maxSteps: maxSteps,
		maxDepth: DefaultMaxFormulaDepth,
	}
	v, err := s.run(e)
	return v, s.steps, err
}

type scope struct {
	env      Env
	done     map[string]Value
	busy     map[string]bool
	steps    int
	maxSteps int
	letDepth int
	maxDepth int
}

func (s *scope) step() error {
	s.steps++
	if s.maxSteps > 0 && s.steps > s.maxSteps {
		return fmt.Errorf("formula evaluation exceeds limit of %d steps", s.maxSteps)
	}
	return nil
}

func (s *scope) lookup(name string) (Value, error) {
	if v, ok := s.env.Values[name]; ok {
		return v, nil
	}
	if v, ok := s.done[name]; ok {
		return v, nil
	}
	source, ok := s.env.Lets[name]
	if !ok {
		if c, ok := constants[name]; ok {
			return NumberValue(c), nil
		}
		return Value{}, fmt.Errorf("unknown name %q", name)
	}
	if s.busy[name] {
		return Value{}, fmt.Errorf("%q refers to itself", name)
	}
	if s.maxDepth > 0 && s.letDepth >= s.maxDepth {
		return Value{}, fmt.Errorf("formula let depth exceeds limit of %d", s.maxDepth)
	}
	e, err := compileFormula(source)
	if err != nil {
		return Value{}, fmt.Errorf("%s: %w", name, err)
	}
	s.busy[name] = true
	s.letDepth++
	v, err := s.run(e)
	s.letDepth--
	delete(s.busy, name)
	if err == nil {
		s.done[name] = v
	}
	return v, err
}

func (s *scope) run(e *expr) (Value, error) {
	if err := s.step(); err != nil {
		return Value{}, err
	}
	switch e.kind {
	case eNum:
		return NumberValue(e.num), nil
	case eStr:
		return StringValue(e.str), nil
	case eBool:
		return BoolValue(e.b), nil
	case eNull:
		return Value{}, nil
	case eRef:
		return s.lookup(e.name)
	case eUnary:
		v, err := s.run(e.args[0])
		if err != nil {
			return v, err
		}
		if e.name == "!" {
			return BoolValue(!truthy(v)), nil
		}
		x, err := toNum(v)
		if e.name == "-" {
			x = -x
		}
		return NumberValue(x), err
	case eTernary:
		cond, err := s.run(e.args[0])
		if err != nil {
			return cond, err
		}
		if truthy(cond) {
			return s.run(e.args[1])
		}
		return s.run(e.args[2])
	case eCall:
		args := make([]Value, len(e.args))
		for i, a := range e.args {
			v, err := s.run(a)
			if err != nil {
				return v, err
			}
			args[i] = v
		}
		return functions[e.name].run(args)
	case eBin:
		return s.binary(e)
	}
	return Value{}, errors.New("not a formula")
}

func (s *scope) binary(e *expr) (Value, error) {
	left, err := s.run(e.args[0])
	if err != nil {
		return left, err
	}
	switch e.name {
	case "&&":
		if !truthy(left) {
			return BoolValue(false), nil
		}
		return s.run(e.args[1])
	case "||":
		if truthy(left) {
			return left, nil
		}
		return s.run(e.args[1])
	}
	right, err := s.run(e.args[1])
	if err != nil {
		return right, err
	}
	switch e.name {
	case "==":
		return BoolValue(strictEqual(left, right)), nil
	case "!=":
		return BoolValue(!strictEqual(left, right)), nil
	case "+":
		if left.Kind == ValString || right.Kind == ValString {
			return StringValue(left.String() + right.String()), nil
		}
	}
	x, err := toNum(left)
	if err != nil {
		return Value{}, err
	}
	y, err := toNum(right)
	if err != nil {
		return Value{}, err
	}
	switch e.name {
	case "**", "^":
		return NumberValue(math.Pow(x, y)), nil
	case "+":
		return NumberValue(x + y), nil
	case "-":
		return NumberValue(x - y), nil
	case "*":
		return NumberValue(x * y), nil
	case "/":
		return NumberValue(x / y), nil
	case "%":
		return NumberValue(math.Mod(x, y)), nil
	case "<":
		return BoolValue(x < y), nil
	case "<=":
		return BoolValue(x <= y), nil
	case ">":
		return BoolValue(x > y), nil
	case ">=":
		return BoolValue(x >= y), nil
	}
	return Value{}, fmt.Errorf("unknown operator %q", e.name)
}

// printFormula serializes an expression as formula source. Every inner
// subexpression is parenthesized so no result depends on precedence. It
// reports false for a node no formula can hold.
func printFormula(e *expr) (string, bool) { return printExpr(e, true) }

func printExpr(e *expr, root bool) (string, bool) {
	wrap := func(s string) string {
		if root {
			return s
		}
		return "(" + s + ")"
	}
	parts := make([]string, len(e.args))
	for i, a := range e.args {
		text, ok := printExpr(a, false)
		if !ok {
			return "", false
		}
		parts[i] = text
	}
	switch e.kind {
	case eStr:
		return quoteFormula(e.str), true
	case eNum:
		return formatNumber(e.num), true
	case eBool:
		return strconv.FormatBool(e.b), true
	case eRef:
		return e.name, true
	case eCall:
		return e.name + "(" + strings.Join(parts, ", ") + ")", true
	case eBin:
		// Unary minus binds looser than `**`, so a negative literal base keeps
		// its parentheses or the sign flips.
		if (e.name == "**" || e.name == "^") && e.args[0].kind == eNum && e.args[0].num < 0 {
			parts[0] = "(" + parts[0] + ")"
		}
		return wrap(parts[0] + " " + e.name + " " + parts[1]), true
	case eUnary:
		return wrap(e.name + parts[0]), true
	case eTernary:
		return wrap(parts[0] + " ? " + parts[1] + " : " + parts[2]), true
	}
	return "", false
}

var formulaEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

func quoteFormula(s string) string { return `"` + formulaEscaper.Replace(s) + `"` }

// InitialEnv is the environment before the user touches anything: each input
// at its default value, plus the document's `let` formulas.
func (d *Doc) InitialEnv() Env {
	values := map[string]Value{}
	var visit func(n *Node)
	visit = func(n *Node) {
		if n == nil {
			return
		}
		switch n.Type {
		case TypeStack, TypeRow, TypeTabs:
			for _, child := range n.Children {
				visit(child)
			}
			return
		case TypeMath:
			for _, point := range mathPoints(n) {
				values[point.id+"X"] = NumberValue(point.x)
				values[point.id+"Y"] = NumberValue(point.y)
			}
		}
		if v, ok := inputDefault(n); ok && n.ID != "" {
			values[n.ID] = v
		}
	}
	visit(d.Root)
	return Env{Values: values, Lets: d.Lets}
}

func inputDefault(n *Node) (Value, bool) {
	lit := n.Value.Lit
	switch n.Type {
	case TypeSlider, TypeNumber:
		return lit, true
	case TypeToggle:
		return BoolValue(lit.Kind == ValBool && lit.Bool), true
	case TypeChoice:
		if n.Multi {
			if lit.Kind == ValList {
				return lit, true
			}
			return ListValue(), true
		}
		if lit.Kind != ValNull || len(n.Options) == 0 {
			return lit, true
		}
		return n.Options[0].ChoiceValue(), true
	case TypeInput:
		if lit.Kind == ValString {
			return lit, true
		}
		return StringValue(""), true
	case TypeFlow, TypeMap:
		return StringValue(""), true
	case TypeMath:
		return Value{}, true
	case TypeChart:
		if n.Kind == "scatter" {
			return ListValue(), true
		}
	}
	return Value{}, false
}

// ChoiceValue is the value a choice takes when this option is picked.
func (o Option) ChoiceValue() Value {
	if o.Value.Kind != ValNull {
		return o.Value
	}
	return StringValue(o.Label)
}

type mathPoint struct {
	id   string
	x, y float64
}

func mathPoints(n *Node) []mathPoint {
	list, _ := n.Raw["mathPoints"].([]any)
	var out []mathPoint
	for _, item := range list {
		m, _ := item.(map[string]any)
		id, _ := m["id"].(string)
		x, _ := m["x"].(float64)
		y, _ := m["y"].(float64)
		if id != "" {
			out = append(out, mathPoint{id, x, y})
		}
	}
	return out
}
