package deepui

// The lexer is a port of OpenUI Lang's lexer (MIT, Copyright (c) 2011-2024
// Thesys Inc.) as adapted by dsh-deep-view: `**` and `^` are operators, an
// unclosed string stops at the end of its line, and every token carries its
// byte offset so a dropped line reports its line number.

import (
	"strconv"
	"strings"
	"unicode/utf16"
)

type tokKind uint8

const (
	tNewline tokKind = iota
	tLParen
	tRParen
	tLBrack
	tRBrack
	tLBrace
	tRBrace
	tComma
	tColon
	tEquals
	tTrue
	tFalse
	tNull
	tEOF
	tStr
	tNum
	tIdent // lowercase: a reference or a formula function
	tType  // PascalCase: a component or a reference
	tDot
	tPlus
	tMinus
	tStar
	tSlash
	tPercent
	tEqEq
	tNotEq
	tGreater
	tLess
	tGreaterEq
	tLessEq
	tAnd
	tOr
	tNot
	tQuestion
	tPow
	tCaret
	tInvalid
)

type token struct {
	kind  tokKind
	str   string // tStr value, tIdent / tType name
	num   float64
	start int
}

var punct = map[byte]tokKind{
	'(': tLParen, ')': tRParen, '[': tLBrack, ']': tRBrack, '{': tLBrace, '}': tRBrace,
	',': tComma, ':': tColon, '?': tQuestion, '+': tPlus, '^': tCaret, '%': tPercent,
}

// twoChar maps a first character to (kind alone, second character, kind of the pair).
var twoChar = map[byte]struct {
	alone  tokKind
	second byte
	pair   tokKind
}{
	'=': {tEquals, '=', tEqEq},
	'!': {tNot, '=', tNotEq},
	'>': {tGreater, '=', tGreaterEq},
	'<': {tLess, '=', tLessEq},
	'*': {tStar, '*', tPow},
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }

// numberEnd is the end offset of a number literal at from, or -1. It follows
// /(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?/: `10.` and `.5` are numbers, and an
// exponent belongs to the number only when digits follow it.
func numberEnd(src string, from int) int {
	n, j := len(src), from
	for j < n && isDigit(src[j]) {
		j++
	}
	if j > from {
		if j < n && src[j] == '.' {
			j++
			for j < n && isDigit(src[j]) {
				j++
			}
		}
	} else if j+1 < n && src[j] == '.' && isDigit(src[j+1]) {
		j += 2
		for j < n && isDigit(src[j]) {
			j++
		}
	} else {
		return -1
	}
	if j < n && (src[j] == 'e' || src[j] == 'E') {
		k := j + 1
		if k < n && (src[k] == '+' || src[k] == '-') {
			k++
		}
		if k < n && isDigit(src[k]) {
			for k < n && isDigit(src[k]) {
				k++
			}
			j = k
		}
	}
	return j
}

// tokenize splits source into tokens. Newlines are significant; other
// whitespace and unknown characters are skipped. The last token is tEOF.
func tokenize(src string) []token {
	var toks []token
	n := len(src)
	i := 0
	emit := func(k tokKind, width int) {
		toks = append(toks, token{kind: k, start: i})
		i += width
	}
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			emit(tNewline, 1)
			continue
		}
		if k, ok := punct[c]; ok {
			emit(k, 1)
			continue
		}
		if tc, ok := twoChar[c]; ok {
			if i+1 < n && src[i+1] == tc.second {
				emit(tc.pair, 2)
			} else {
				emit(tc.alone, 1)
			}
			continue
		}
		switch {
		case c == '&' || c == '|':
			// A lone & or | is no operator: skip it so the line fails to parse.
			if i+1 < n && src[i+1] == c {
				if c == '&' {
					emit(tAnd, 2)
				} else {
					emit(tOr, 2)
				}
			} else {
				i++
			}
			continue
		case c == '.' && numberEnd(src, i) < 0:
			emit(tDot, 1)
			continue
		case c == '#' || c == '/' && i+1 < n && src[i+1] == '/':
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		case c == '/':
			emit(tSlash, 1)
			continue
		case c == '"':
			start := i
			var s string
			s, i = lexDouble(src, i)
			toks = append(toks, token{kind: tStr, str: s, start: start})
			continue
		case c == '\'':
			start := i
			var s string
			s, i = lexSingle(src, i)
			toks = append(toks, token{kind: tStr, str: s, start: start})
			continue
		case c == '-':
			if afterValue(toks) || numberEnd(src, i+1) < 0 {
				emit(tMinus, 1)
				continue
			}
		}
		from := i
		if c == '-' {
			from++
		}
		if end := numberEnd(src, from); end >= 0 {
			// A literal that overflows emits an invalid token so the line is
			// dropped instead of carrying Inf into a view or disappearing into
			// a trailing comma.
			if v, err := strconv.ParseFloat(src[i:end], 64); err == nil {
				toks = append(toks, token{kind: tNum, num: v, start: i})
			} else {
				toks = append(toks, token{kind: tInvalid, start: i})
			}
			i = end
			continue
		}
		if isAlpha(c) {
			start := i
			for i < n && (isAlpha(src[i]) || isDigit(src[i])) {
				i++
			}
			word := src[start:i]
			switch {
			case word == "true":
				toks = append(toks, token{kind: tTrue, start: start})
			case word == "false":
				toks = append(toks, token{kind: tFalse, start: start})
			case word == "null":
				toks = append(toks, token{kind: tNull, start: start})
			case c >= 'A' && c <= 'Z':
				toks = append(toks, token{kind: tType, str: word, start: start})
			default:
				toks = append(toks, token{kind: tIdent, str: word, start: start})
			}
			continue
		}
		i++
	}
	return append(toks, token{kind: tEOF, start: n})
}

func afterValue(toks []token) bool {
	if len(toks) == 0 {
		return false
	}
	switch toks[len(toks)-1].kind {
	case tNum, tStr, tIdent, tType, tRParen, tRBrack, tTrue, tFalse, tNull:
		return true
	}
	return false
}

// lexDouble reads a JSON-style string at i. It ends at the closing quote or,
// unclosed, at the end of the line, so a missing quote never swallows the
// statements after it.
func lexDouble(src string, i int) (string, int) {
	n, start := len(src), i
	i++
	closed := false
	for i < n {
		if src[i] == '\n' {
			break
		}
		if src[i] == '\\' {
			if i+1 < n && src[i+1] == '\n' {
				break
			}
			i += 2
			continue
		}
		if src[i] == '"' {
			i++
			closed = true
			break
		}
		i++
	}
	if i > n {
		i = n
	}
	body := src[start+1 : i]
	if closed {
		body = body[:len(body)-1]
	}
	if s, ok := unescapeJSON(body); ok {
		return s, i
	}
	// A malformed escape mid-stream keeps the raw text.
	return body, i
}

func unescapeJSON(body string) (string, bool) {
	if !strings.ContainsRune(body, '\\') {
		return body, true
	}
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if i+1 >= len(body) {
			return "", false
		}
		i++
		switch body[i] {
		case '"', '\\', '/':
			b.WriteByte(body[i])
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			r, ok := hex4(body, i+1)
			if !ok {
				return "", false
			}
			i += 4
			if utf16.IsSurrogate(rune(r)) && strings.HasPrefix(body[i+1:], "\\u") {
				if lo, ok := hex4(body, i+3); ok {
					if pair := utf16.DecodeRune(rune(r), rune(lo)); pair != '\uFFFD' {
						b.WriteRune(pair)
						i += 6
						continue
					}
				}
			}
			b.WriteRune(rune(r))
		default:
			return "", false
		}
	}
	return b.String(), true
}

func hex4(s string, at int) (uint16, bool) {
	if at+4 > len(s) {
		return 0, false
	}
	v, err := strconv.ParseUint(s[at:at+4], 16, 16)
	return uint16(v), err == nil
}

func lexSingle(src string, i int) (string, int) {
	n := len(src)
	i++
	var b strings.Builder
	for i < n {
		c := src[i]
		if c == '\n' {
			break
		}
		if c == '\\' {
			if i+1 < n && src[i+1] == '\n' {
				break
			}
			i++
			if i < n {
				switch src[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(src[i])
				}
				i++
			}
			continue
		}
		if c == '\'' {
			i++
			break
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), i
}

// stripComments removes // and # comments outside strings, one line at a time,
// keeping every newline so line numbers stay true.
func stripComments(src string) string {
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		lines[i] = stripLineComment(line)
	}
	return strings.Join(lines, "\n")
}

func stripLineComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(line) {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch {
		case c == '"' || c == '\'':
			quote = c
		case c == '#' || c == '/' && i+1 < len(line) && line[i+1] == '/':
			return strings.TrimRight(line[:i], " \t\r")
		}
	}
	return line
}

// unclosed reports whether text ends inside a string or an open bracket.
func unclosed(text string) bool {
	var stack []byte
	var quote byte
	esc := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case esc:
			esc = false
		case quote != 0:
			if c == '\\' {
				esc = true
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(' || c == '[' || c == '{':
			stack = append(stack, c)
		case len(stack) > 0 && (c == ')' && stack[len(stack)-1] == '(' || c == ']' && stack[len(stack)-1] == '[' || c == '}' && stack[len(stack)-1] == '{'):
			stack = stack[:len(stack)-1]
		}
	}
	return quote != 0 || len(stack) > 0
}
