package deepui

// The statement splitter and the Pratt expression parser are ports of OpenUI
// Lang (MIT, Copyright (c) 2011-2024 Thesys Inc.) as adapted by dsh-deep-view:
// a lowercase call is a formula function, `**` and `^` bind tighter than unary
// minus and are right-associative, and the parser reports its first problem
// instead of throwing.

import (
	"fmt"
	"sort"
	"strconv"
)

type exprKind uint8

const (
	eComp exprKind = iota // component call: Metric("Total", 42)
	eCall                 // formula function call: round(a / b, 2)
	eStr
	eNum
	eBool
	eNull
	eArr
	eObj
	eRef // a name
	eBin
	eUnary
	eTernary
)

// expr is one AST node. args holds call arguments, array elements, object
// values (keys alongside), binary [left, right], unary [operand] and ternary
// [cond, then, else].
type expr struct {
	kind exprKind
	name string // call or reference name, or operator
	str  string
	num  float64
	b    bool
	args []*expr
	keys []string
}

const maxDepth = 64

var opText = map[tokKind]string{
	tPlus: "+", tMinus: "-", tStar: "*", tSlash: "/", tPercent: "%", tEqEq: "==", tNotEq: "!=",
	tGreater: ">", tLess: "<", tGreaterEq: ">=", tLessEq: "<=", tAnd: "&&", tOr: "||",
	tPow: "**", tCaret: "^",
}

var infixPrec = map[tokKind]int{
	tQuestion: 1, tOr: 2, tAnd: 3, tEqEq: 4, tNotEq: 4,
	tGreater: 5, tLess: 5, tGreaterEq: 5, tLessEq: 5,
	tPlus: 6, tMinus: 6, tStar: 7, tSlash: 7, tPercent: 7,
}

var punctText = map[tokKind]string{
	tLParen: "(", tRParen: ")", tLBrack: "[", tRBrack: "]", tLBrace: "{", tRBrace: "}",
	tComma: ",", tColon: ":", tEquals: "=", tDot: ".", tNot: "!", tQuestion: "?",
}

func tokenText(t token) string {
	switch t.kind {
	case tNewline, tEOF:
		return "end of line"
	case tStr:
		return strconv.Quote(t.str)
	case tNum:
		return formatNumber(t.num)
	case tIdent, tType:
		return t.str
	case tTrue:
		return "true"
	case tFalse:
		return "false"
	case tNull:
		return "null"
	}
	if s, ok := punctText[t.kind]; ok {
		return `"` + s + `"`
	}
	if s, ok := opText[t.kind]; ok {
		return `"` + s + `"`
	}
	return "token"
}

type exprParser struct {
	toks    []token
	pos     int
	depth   int
	problem string
}

// parseExpression parses the tokens of one statement's right-hand side. It
// never fails outright: problem names the first thing it could not read.
func parseExpression(toks []token) (*expr, string) {
	p := &exprParser{toks: toks}
	node := p.expr(0)
	if p.problem == "" && p.pos < len(toks) {
		p.fail("unexpected " + tokenText(p.cur()))
	}
	return node, p.problem
}

func (p *exprParser) fail(msg string) {
	if p.problem == "" {
		p.problem = msg
	}
}

func (p *exprParser) cur() token {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return token{kind: tEOF}
}

func (p *exprParser) peek(offset int) tokKind {
	if p.pos+offset < len(p.toks) {
		return p.toks[p.pos+offset].kind
	}
	return tEOF
}

func (p *exprParser) adv() token {
	t := p.cur()
	p.pos++
	return t
}

func (p *exprParser) tooDeep() bool {
	if p.depth < maxDepth {
		return false
	}
	p.fail(fmt.Sprintf("expression nesting exceeds limit of %d", maxDepth))
	p.pos = len(p.toks)
	return true
}

func (p *exprParser) expr(minPrec int) *expr {
	if p.tooDeep() {
		return &expr{kind: eNull}
	}
	p.depth++
	defer func() { p.depth-- }()
	left := p.unary()
	for {
		prec, ok := infixPrec[p.cur().kind]
		if !ok || prec <= minPrec {
			return left
		}
		left = p.infix(left, prec)
	}
}

// unary binds looser than exponentiation: `-x ^ 2` is `-(x ^ 2)`.
func (p *exprParser) unary() *expr {
	if p.tooDeep() {
		return &expr{kind: eNull}
	}
	t := p.cur()
	if t.kind == tNot || t.kind == tMinus || t.kind == tPlus {
		p.adv()
		op := map[tokKind]string{tNot: "!", tMinus: "-", tPlus: "+"}[t.kind]
		p.depth++
		defer func() { p.depth-- }()
		return &expr{kind: eUnary, name: op, args: []*expr{p.unary()}}
	}
	// The lexer folds a leading `-` into a number, so `-1 ** n` arrives as one
	// token; in unary position it still means `-(1 ** n)`.
	if t.kind == tNum && t.num < 0 && (p.peek(1) == tPow || p.peek(1) == tCaret) {
		p.adv()
		op := p.adv()
		pow := &expr{kind: eBin, name: opText[op.kind], args: []*expr{{kind: eNum, num: -t.num}, p.unary()}}
		return &expr{kind: eUnary, name: "-", args: []*expr{pow}}
	}
	left := p.primary()
	if k := p.cur().kind; k == tPow || k == tCaret {
		p.adv()
		return &expr{kind: eBin, name: opText[k], args: []*expr{left, p.unary()}}
	}
	return left
}

func (p *exprParser) primary() *expr {
	t := p.cur()
	switch t.kind {
	case tStr:
		p.adv()
		return &expr{kind: eStr, str: t.str}
	case tNum:
		p.adv()
		return &expr{kind: eNum, num: t.num}
	case tTrue, tFalse:
		p.adv()
		return &expr{kind: eBool, b: t.kind == tTrue}
	case tNull:
		p.adv()
		return &expr{kind: eNull}
	case tLBrack:
		return p.array()
	case tLBrace:
		return p.object()
	case tType, tIdent:
		if p.peek(1) == tLParen {
			if t.kind == tType {
				return p.call(eComp)
			}
			return p.call(eCall)
		}
		p.adv()
		return &expr{kind: eRef, name: t.str}
	case tLParen:
		p.adv()
		inner := p.expr(0)
		if p.cur().kind == tRParen {
			p.adv()
		} else {
			p.fail(`unclosed "("`)
		}
		return inner
	}
	p.fail("unexpected " + tokenText(t))
	p.adv()
	return &expr{kind: eNull}
}

func (p *exprParser) infix(left *expr, prec int) *expr {
	t := p.adv()
	if t.kind == tQuestion {
		then := p.expr(0)
		if p.cur().kind == tColon {
			p.adv()
		} else {
			p.fail(`expected ":" in the conditional expression`)
		}
		return &expr{kind: eTernary, args: []*expr{left, then, p.expr(0)}}
	}
	return &expr{kind: eBin, name: opText[t.kind], args: []*expr{left, p.expr(prec)}}
}

// list reads comma-separated expressions up to the closing token.
func (p *exprParser) list(close tokKind, open string) []*expr {
	var out []*expr
	for p.cur().kind != close && p.cur().kind != tEOF {
		out = append(out, p.expr(0))
		if p.cur().kind == tComma {
			p.adv()
			continue
		}
		if p.cur().kind != close {
			p.fail("unexpected " + tokenText(p.cur()))
			break
		}
	}
	if p.cur().kind == close {
		p.adv()
	} else {
		p.fail(`unclosed "` + open + `"`)
	}
	return out
}

func (p *exprParser) call(kind exprKind) *expr {
	name := p.adv().str
	p.adv() // (
	return &expr{kind: kind, name: name, args: p.list(tRParen, "(")}
}

func (p *exprParser) array() *expr {
	p.adv()
	return &expr{kind: eArr, args: p.list(tRBrack, "[")}
}

func (p *exprParser) object() *expr {
	p.adv()
	obj := &expr{kind: eObj}
	for p.cur().kind != tRBrace && p.cur().kind != tEOF {
		kt := p.cur()
		if kt.kind != tIdent && kt.kind != tStr && kt.kind != tType && kt.kind != tNum {
			p.fail("unexpected " + tokenText(kt) + " where an object key belongs")
			p.adv()
			break
		}
		p.adv()
		key := kt.str
		if kt.kind == tNum {
			key = formatNumber(kt.num)
		}
		if p.cur().kind == tColon {
			p.adv()
		} else {
			p.fail(`expected ":" after ` + key)
		}
		obj.keys = append(obj.keys, key)
		obj.args = append(obj.args, p.expr(0))
		if p.cur().kind == tComma {
			p.adv()
			continue
		}
		if p.cur().kind != tRBrace {
			p.fail("unexpected " + tokenText(p.cur()))
			break
		}
	}
	if p.cur().kind == tRBrace {
		p.adv()
	} else {
		p.fail(`unclosed "{"`)
	}
	return obj
}

// rawStmt is one `name = ...` statement before its expression is parsed.
type rawStmt struct {
	id         string
	toks       []token
	start, end int
}

type skip struct {
	start  int
	reason string
}

func startsStatement(toks []token, i int) bool {
	return i+1 < len(toks) && (toks[i].kind == tIdent || toks[i].kind == tType) && toks[i+1].kind == tEquals
}

// split cuts the token stream into statements at newlines outside brackets
// and outside a ternary that continues on the next line. A statement whose
// bracket is still open ends when the next line opens a new `name =`, so one
// broken line never swallows the lines after it.
func split(toks []token) ([]rawStmt, []skip) {
	var stmts []rawStmt
	var skips []skip
	pos := 0
	toLineEnd := func() {
		for pos < len(toks) && toks[pos].kind != tNewline && toks[pos].kind != tEOF {
			pos++
		}
	}
	for pos < len(toks) {
		for pos < len(toks) && toks[pos].kind == tNewline {
			pos++
		}
		if pos >= len(toks) || toks[pos].kind == tEOF {
			break
		}
		head := toks[pos]
		if head.kind != tIdent && head.kind != tType {
			toLineEnd()
			skips = append(skips, skip{head.start, "expected a statement that starts with a name"})
			continue
		}
		pos++
		if pos >= len(toks) || toks[pos].kind != tEquals {
			toLineEnd()
			skips = append(skips, skip{head.start, `expected "=" after ` + head.str})
			continue
		}
		pos++
		var body []token
		depth, ternary := 0, 0
		for pos < len(toks) && toks[pos].kind != tEOF {
			k := toks[pos].kind
			if k == tNewline {
				peek := pos + 1
				for peek < len(toks) && toks[peek].kind == tNewline {
					peek++
				}
				if depth <= 0 && ternary <= 0 {
					if peek < len(toks) && toks[peek].kind == tQuestion {
						pos++
						continue
					}
					break
				}
				if startsStatement(toks, peek) {
					break
				}
				pos++
				continue
			}
			switch {
			case k == tLParen || k == tLBrack || k == tLBrace:
				depth++
			case (k == tRParen || k == tRBrack || k == tRBrace) && depth > 0:
				depth--
			case k == tQuestion && depth == 0:
				ternary++
			case k == tColon && depth == 0 && ternary > 0:
				ternary--
			}
			body = append(body, toks[pos])
			pos++
		}
		end := toks[len(toks)-1].start
		if pos < len(toks) {
			end = toks[pos].start
		}
		if len(body) == 0 {
			skips = append(skips, skip{head.start, head.str + " = has no expression"})
			continue
		}
		stmts = append(stmts, rawStmt{id: head.str, toks: body, start: head.start, end: end})
	}
	return stmts, skips
}

type stmt struct {
	id   string
	e    *expr
	line int
}

type program struct {
	stmts      map[string]*stmt // a later statement replaces an earlier one
	dropped    []Problem
	incomplete bool
}

const reasonUnclosed = "unclosed string or bracket"

// parseProgram reads every statement. A statement whose string or bracket is
// still open is dropped rather than rendered half-written.
func parseProgram(src string) *program {
	cleaned := stripComments(src)
	var newlines []int
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] == '\n' {
			newlines = append(newlines, i)
		}
	}
	lineAt := func(off int) int { return 1 + sort.SearchInts(newlines, off) }

	prog := &program{stmts: map[string]*stmt{}}
	raws, skips := split(tokenize(cleaned))
	for i, raw := range raws {
		line := lineAt(raw.start)
		if unclosed(cleaned[raw.start:raw.end]) {
			prog.dropped = append(prog.dropped, Problem{line, raw.id + ": " + reasonUnclosed})
			if i == len(raws)-1 {
				prog.incomplete = true
			}
			continue
		}
		e, problem := parseExpression(raw.toks)
		if problem != "" {
			prog.dropped = append(prog.dropped, Problem{line, raw.id + ": " + problem})
			continue
		}
		prog.stmts[raw.id] = &stmt{id: raw.id, e: e, line: line}
	}
	for _, s := range skips {
		prog.dropped = append(prog.dropped, Problem{lineAt(s.start), s.reason})
	}
	return prog
}
