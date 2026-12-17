package deepui

import (
	"math"
	"strconv"
	"strings"
)

// ValueKind discriminates Value.
type ValueKind uint8

const (
	ValNull ValueKind = iota
	ValNumber
	ValString
	ValBool
	ValList // a multi-select choice value, or a scatter selection
)

// Value is a literal or a formula result.
type Value struct {
	Kind ValueKind
	Num  float64
	Str  string
	Bool bool
	List []Value
}

func NumberValue(f float64) Value  { return Value{Kind: ValNumber, Num: f} }
func StringValue(s string) Value   { return Value{Kind: ValString, Str: s} }
func BoolValue(b bool) Value       { return Value{Kind: ValBool, Bool: b} }
func ListValue(vs ...Value) Value  { return Value{Kind: ValList, List: append([]Value{}, vs...)} }

// String shows a value as text. A number loses float noise: 0.1 + 0.2 shows
// 0.3.
func (v Value) String() string {
	switch v.Kind {
	case ValNumber:
		if math.IsInf(v.Num, 0) || math.IsNaN(v.Num) {
			return formatNumber(v.Num)
		}
		clean, _ := strconv.ParseFloat(strconv.FormatFloat(v.Num, 'g', 12, 64), 64)
		return formatNumber(clean)
	case ValString:
		return v.Str
	case ValBool:
		return strconv.FormatBool(v.Bool)
	case ValList:
		parts := make([]string, len(v.List))
		for i, item := range v.List {
			parts[i] = item.String()
		}
		return strings.Join(parts, ",")
	}
	return ""
}

// formatNumber prints a number the way JavaScript's String(number) does for
// the values a view holds: no trailing `.0`, no exponent below 1e21.
func formatNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	if a := math.Abs(f); a == 0 || (a >= 1e-6 && a < 1e21) {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func truthy(v Value) bool {
	switch v.Kind {
	case ValNumber:
		return v.Num != 0 && !math.IsNaN(v.Num)
	case ValString:
		return v.Str != ""
	case ValBool:
		return v.Bool
	case ValList:
		return true
	}
	return false
}

// strictEqual is JavaScript ===: lists never compare equal.
func strictEqual(a, b Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case ValNull:
		return true
	case ValNumber:
		return a.Num == b.Num
	case ValString:
		return a.Str == b.Str
	case ValBool:
		return a.Bool == b.Bool
	}
	return false
}
