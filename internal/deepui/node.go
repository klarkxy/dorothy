// Package deepui turns deepui-lang source, the line-per-statement language an
// ACP agent writes inside ```deepui fences, into a typed view tree.
//
// The pipeline is lexer -> parser -> lower, ported from the dsh-deep-view
// TypeScript plugin (itself vendored from OpenUI Lang, MIT). Partial input
// never fails: a name the source has not written yet becomes a Placeholder
// node so a renderer can draw a skeleton in the slot it will fill.
package deepui

// Type is a component type, the `type` of a ViewNode in the TS contract.
type Type string

const (
	TypeStack    Type = "stack"
	TypeRow      Type = "row"
	TypeTabs     Type = "tabs"
	TypeText     Type = "text"
	TypeCallout  Type = "callout"
	TypeBadge    Type = "badge"
	TypeMetric   Type = "metric"
	TypeProgress Type = "progress"
	TypeTable    Type = "table"
	TypeChart    Type = "chart"
	TypeSteps    Type = "steps"
	TypeSources  Type = "sources"
	TypeImage    Type = "image"
	TypeFlow     Type = "flow"
	TypeMath     Type = "math"
	TypeMap      Type = "map"
	TypeSlider   Type = "slider"
	TypeNumber   Type = "number"
	TypeChoice   Type = "choice"
	TypeToggle   Type = "toggle"
	TypeInput    Type = "input"
	TypeOptions  Type = "options"
	TypeSubmit   Type = "submit"

	// TypePlaceholder marks a slot whose definition has not been written yet.
	// It never comes from the source; see Node.Placeholder.
	TypePlaceholder Type = "placeholder"
)

// Shape is the skeleton a placeholder draws.
type Shape string

const (
	ShapeBlock  Shape = "block"
	ShapeMetric Shape = "metric"
	ShapeRows   Shape = "rows"
	ShapeChart  Shape = "chart"
)

// Shape is the skeleton that stands in for a component of this type.
func (t Type) Shape() Shape {
	switch t {
	case TypeMetric:
		return ShapeMetric
	case TypeTable:
		return ShapeRows
	case TypeChart:
		return ShapeChart
	}
	return ShapeBlock
}

// Prop is a property that is either a literal or a formula. The zero Prop is
// unset.
type Prop struct {
	Lit     Value  // the value when Formula is empty
	Formula string // formula source, evaluated with Eval
}

// IsSet reports whether the source gave this property.
func (p Prop) IsSet() bool { return p.Formula != "" || p.Lit.Kind != ValNull }

// Resolve returns the literal, or evaluates the formula against env.
func (p Prop) Resolve(env Env) (Value, error) {
	if p.Formula == "" {
		return p.Lit, nil
	}
	return Eval(p.Formula, env)
}

// Placeholder describes a slot the source has not filled yet.
type Placeholder struct {
	// Expect is the component that will fill the slot, or "" when only a name
	// is known (`root = Stack([a, b])` before `b = ...` arrives).
	Expect Type
	// Awaiting lists the undefined names the slot waits for.
	Awaiting []string
}

// Shape is the skeleton the placeholder draws.
func (p *Placeholder) Shape() Shape { return p.Expect.Shape() }

// Node is one component. Which fields are meaningful depends on Type, as in
// the TS ViewNode contract; unset fields keep their zero value.
type Node struct {
	Type Type
	ID   string

	// Placeholder is set exactly when Type is TypePlaceholder.
	Placeholder *Placeholder

	// stack, row, tabs
	Children []*Node

	Label   string
	Text    Prop
	Value   Prop // a literal list for a multi-select choice
	Tone    Prop
	Caption Prop
	Unit    string

	// metric
	Delta      Prop
	DeltaLabel string
	DeltaTone  string
	Trend      []float64
	Target     Prop // also the chart target line

	// progress
	Percent    Prop
	Max        Prop // also the slider / number upper bound
	ValueLabel Prop
	Segments   []Segment
	Variant    string

	// table
	Columns           []Column
	Rows              [][]Cell
	Sortable          bool
	HighlightRows     []int
	FreezeFirstColumn bool

	// chart
	Kind        string
	Categories  []Value
	Series      []Series
	Stacked     bool
	Annotations []Annotation
	Data        []map[string]Value // scatter rows: open records
	XKey        string
	YKey        string
	ColorKey    string
	Select      string

	// steps, sources
	StepItems   []StepItem
	SourceItems []SourceItem
	Collapsible bool
	Numbered    bool

	// image
	Src string
	Alt string

	// flow
	Nodes     []FlowNode
	Edges     []FlowEdge
	Direction string
	Groups    []FlowGroup

	// slider, number, choice, toggle, input, options
	Min               Prop
	Step              Prop
	Options           []Option
	Multi             bool
	AllowCustom       bool
	CustomPlaceholder string
	PlaceholderText   string // `placeholder` of an input
	Multiline         bool
	ReadOnly          bool
	MaxLength         int

	// Raw holds the props of math and map, which this package parses but does
	// not model. Values are string, float64, bool, nil, []any, map[string]any,
	// and a formula as map[string]any{"=": source}.
	Raw map[string]any
}

// Cell is a table cell: a value, or a badge drawn in the cell.
type Cell struct {
	Value Prop
	Badge *Node
}

type Column struct {
	Key, Label, Format, Currency string
}

type Series struct {
	Name   string
	Values []Prop
	Type   string
}

type Segment struct {
	Label string
	Value Prop
	Tone  string
}

type Annotation struct {
	Label    string
	Value    *float64
	Category string
}

type StepItem struct {
	Label                string
	Status, Detail, Time Prop
}

type SourceItem struct {
	Label, URL string
}

type FlowNode struct {
	ID, Label, Detail, Tone, Group string
	X, Y                           *float64
	Emphasis                       bool
}

type FlowEdge struct {
	ID, Source, Target, Label, Tone, Style, Flow string
	Width                                        *float64
}

type FlowGroup struct {
	ID, Label           string
	Nodes               []string
	X, Y, Width, Height *float64
}

// Option is a choice option, or an answer option (which has Description).
type Option struct {
	Label       string
	Value       Value // ValNull when absent; the choice value is then Label
	Description string
}

// Problem is something the source got wrong, on a 1-based line of the body.
type Problem struct {
	Line    int
	Message string
}

// Doc is the result of Parse.
type Doc struct {
	Title string
	// Root is nil only when there is no usable `root` statement. While
	// streaming it may itself be a placeholder.
	Root *Node
	// Lets maps each formula statement the view reads to its formula source.
	Lets map[string]string
	// DeclaredNames maps a lowered Node back to the statement variable name that
	// declared it, when any. Kept outside Node so Node value equality is unchanged.
	DeclaredNames map[*Node]string
	// StatementCount is the number of parsed statements in the program.
	StatementCount int
	// Problems are what the lowering rejected, on the line that reads them.
	Problems []Problem
	// Dropped are lines the parser could not read as a statement. A dropped
	// line nothing reads does not keep the document from being Complete.
	Dropped []Problem
	// Unresolved lists names the tree reads that no statement defines yet.
	Unresolved []string
	// Incomplete is true while the last statement still has an open string or
	// bracket.
	Incomplete bool
}

// Complete reports whether the body rendered fully: a root, nothing missing,
// nothing wrong.
func (d *Doc) Complete() bool {
	return d.Root != nil && len(d.Problems) == 0 && len(d.Unresolved) == 0 && !d.Incomplete
}

// spec is one component's deepui-lang signature.
type spec struct {
	typ      Type
	params   []string // positional parameters
	required []string // props whose missing names turn the component into a placeholder
	props    []string // every prop the component accepts
	bound    bool     // input or answer: the statement name becomes its id
}

var components = map[string]spec{
	"Stack":    {TypeStack, []string{"children"}, []string{"children"}, []string{"id", "children", "let", "label"}, false},
	"Row":      {TypeRow, []string{"children"}, []string{"children"}, []string{"id", "children", "let", "label"}, false},
	"Tabs":     {TypeTabs, []string{"label", "children"}, []string{"children"}, []string{"id", "label", "children"}, false},
	"Text":     {TypeText, []string{"text", "tone"}, []string{"text"}, []string{"id", "text", "tone"}, false},
	"Callout":  {TypeCallout, []string{"text", "tone"}, []string{"text"}, []string{"id", "text", "tone"}, false},
	"Badge":    {TypeBadge, []string{"text", "tone"}, []string{"text"}, []string{"id", "text", "tone"}, false},
	"Metric":   {TypeMetric, []string{"label", "value", "unit", "tone", "caption"}, []string{"label", "value"}, []string{"id", "label", "value", "unit", "tone", "caption", "delta", "deltaLabel", "deltaTone", "trend", "target"}, false},
	"Progress": {TypeProgress, []string{"label", "percent", "tone"}, []string{"percent", "value", "max", "segments"}, []string{"id", "label", "percent", "value", "max", "valueLabel", "tone", "segments", "variant"}, false},
	"Table":    {TypeTable, []string{"columns", "rows", "caption"}, []string{"columns", "rows"}, []string{"id", "columns", "rows", "caption", "sortable", "highlightRows", "freezeFirstColumn"}, false},
	"Chart":    {TypeChart, []string{"kind", "categories", "series", "unit", "caption"}, []string{"categories", "series"}, []string{"id", "kind", "categories", "series", "unit", "caption", "stacked", "target", "annotations", "data", "xKey", "yKey", "colorKey", "select"}, false},
	"Steps":    {TypeSteps, []string{"items"}, []string{"items"}, []string{"id", "items", "collapsible"}, false},
	"Sources":  {TypeSources, []string{"items"}, []string{"items"}, []string{"id", "items", "numbered"}, false},
	"Image":    {TypeImage, []string{"src", "alt", "caption"}, []string{"src", "alt"}, []string{"id", "src", "alt", "caption"}, false},
	"Flow":     {TypeFlow, []string{"nodes", "edges", "caption"}, []string{"nodes"}, []string{"id", "nodes", "edges", "caption", "direction", "groups"}, true},
	"Math":     {TypeMath, nil, []string{"mathPoints"}, []string{"id", "mathPoints", "curves", "domain", "range", "caption", "panZoom", "vectors", "intervals"}, true},
	"Map":      {TypeMap, nil, []string{"locations"}, []string{"id", "center", "zoom", "locations", "routes", "caption"}, true},
	"Slider":   {TypeSlider, []string{"label", "min", "max", "value", "step", "unit"}, []string{"min", "max", "value"}, []string{"id", "label", "min", "max", "step", "value", "unit"}, true},
	"Number":   {TypeNumber, []string{"label", "value", "min", "max", "step", "unit"}, []string{"value"}, []string{"id", "label", "min", "max", "step", "value", "unit"}, true},
	"Choice":   {TypeChoice, []string{"label", "options", "value"}, []string{"options"}, []string{"id", "label", "options", "value", "multi", "allowCustom", "customPlaceholder"}, true},
	"Toggle":   {TypeToggle, []string{"label", "value"}, nil, []string{"id", "label", "value"}, true},
	"Input":    {TypeInput, []string{"label", "placeholder", "value"}, []string{"label"}, []string{"id", "label", "placeholder", "value", "multiline", "readOnly", "maxLength"}, true},
	"Options":  {TypeOptions, []string{"options", "multi"}, []string{"options"}, []string{"id", "options", "multi", "allowCustom", "customPlaceholder"}, true},
	"Submit":   {TypeSubmit, []string{"label"}, nil, []string{"id", "label"}, true},
}

// items are the constructors that build list elements rather than nodes.
var items = map[string][]string{
	"Step":   {"label", "status", "detail", "time"},
	"Source": {"label", "url"},
	"Col":    {"key", "label", "format", "currency"},
	"Series": {"name", "values", "type"},
	"Node":   {"label", "detail", "tone"},
	"Edge":   {"source", "target", "label"},
	"Option": {"label", "value"},
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
