package deepui

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func lines(rows ...string) string { return strings.Join(rows, "\n") }

func types(nodes []*Node) []Type {
	out := []Type{}
	for _, n := range nodes {
		out = append(out, n.Type)
	}
	return out
}

func texts(nodes []*Node) []string {
	out := []string{}
	for _, n := range nodes {
		out = append(out, n.Text.Lit.Str)
	}
	return out
}

func hasProblem(list []Problem, line int, substr string) bool {
	for _, p := range list {
		if (line == 0 || p.Line == line) && strings.Contains(p.Message, substr) {
			return true
		}
	}
	return false
}

// complete parses source that must render fully.
func complete(t *testing.T, rows ...string) *Doc {
	t.Helper()
	doc := Parse(lines(rows...))
	if !doc.Complete() {
		t.Fatalf("not complete: problems %v, unresolved %v, incomplete %v, root %v", doc.Problems, doc.Unresolved, doc.Incomplete, doc.Root)
	}
	return doc
}

func resolve(t *testing.T, p Prop, env Env) Value {
	t.Helper()
	v, err := p.Resolve(env)
	if err != nil {
		t.Fatalf("resolve %+v: %v", p, err)
	}
	return v
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestStreamingGrowsThroughForwardReferences(t *testing.T) {
	head := "root = Stack([a, b])\n"
	waiting := Parse(head)
	if waiting.Root == nil || waiting.Root.Type != TypePlaceholder || waiting.Root.Placeholder.Expect != TypeStack {
		t.Fatalf("root before children = %+v, want a stack placeholder", waiting.Root)
	}

	one := Parse(head + "a = Text(\"A\")\n")
	if got := types(one.Root.Children); !reflect.DeepEqual(got, []Type{TypeText, TypePlaceholder}) {
		t.Fatalf("children = %v", got)
	}
	if one.Root.Children[0].Text.Lit.Str != "A" || !reflect.DeepEqual(one.Unresolved, []string{"b"}) || one.Complete() {
		t.Fatalf("one child: %+v unresolved %v", one.Root.Children[0], one.Unresolved)
	}

	both := complete(t, head+"a = Text(\"A\")", "b = Text(\"B\")")
	if got := texts(both.Root.Children); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("texts = %v", got)
	}
}

func TestTruncatedLineNeverRendersHalfANode(t *testing.T) {
	for _, tail := range []string{`b = Text("B`, `b = Text(`, `b = Metric("M", 1`, `b = Row([c`} {
		doc := Parse(lines(`root = Stack([a, b])`, `a = Text("A")`, tail))
		if doc.Complete() || !doc.Incomplete {
			t.Errorf("%s: complete=%v incomplete=%v", tail, doc.Complete(), doc.Incomplete)
		}
		kids := doc.Root.Children
		if len(kids) != 2 || kids[0].Text.Lit.Str != "A" || kids[1].Type != TypePlaceholder {
			t.Errorf("%s: children %v", tail, types(kids))
		}
	}
}

func TestDropsOnlyTheBadLine(t *testing.T) {
	doc := complete(t, `root = Stack([a])`, `a = Text("A")`, `junk = ???`)
	if len(doc.Root.Children) != 1 || !hasProblem(doc.Dropped, 3, "unexpected") {
		t.Fatalf("children %v dropped %v", types(doc.Root.Children), doc.Dropped)
	}
	// The problem names the line that reads the missing name.
	broken := Parse(lines(`root = Stack([a])`, `a = ???`))
	if broken.Complete() || !hasProblem(broken.Problems, 1, "unknown name a") {
		t.Fatalf("problems %v", broken.Problems)
	}
}

func TestOpenTailKeepsBodyIncomplete(t *testing.T) {
	source := lines(`root = Stack([a])`, `a = Text("A")`)
	complete(t, source)
	if doc := Parse(source + "\nb = Text("); doc.Complete() || !doc.Incomplete {
		t.Fatal("open tail should keep the body incomplete")
	}
}

func TestUnclosedStringEndsAtNewline(t *testing.T) {
	for _, bad := range []string{`bad = Text("hello`, `bad = Text('hello`, `bad = Text("hello\`} {
		doc := complete(t, `root = Stack([ok, later])`, `ok = Text("OK")`, bad, `later = Text("L")`)
		if got := texts(doc.Root.Children); !reflect.DeepEqual(got, []string{"OK", "L"}) {
			t.Errorf("%s: %v", bad, got)
		}
	}
	doc := complete(t, `title = "资源估算`, `root = Stack([quantity, total])`, `quantity = Slider("数量", 1, 100, 2)`, `total = Metric("合计", quantity)`)
	if got := types(doc.Root.Children); !reflect.DeepEqual(got, []Type{TypeSlider, TypeMetric}) || doc.Root.Children[1].Label != "合计" {
		t.Fatalf("children %v", got)
	}
}

func TestFormulasLowerAndEvaluate(t *testing.T) {
	doc := complete(t,
		`root = Stack([quantity, squared, caret, ratio, verdict])`,
		`quantity = Slider("数量", 1, 10, 2)`,
		`squared = Metric("平方", quantity ** 2)`,
		`caret = Metric("幂", quantity ^ 2)`,
		`ratio = Metric("比值", round(quantity / 3, 2))`,
		`verdict = Text(quantity > 1 ? "多" : "少")`,
	)
	env := doc.InitialEnv()
	kids := doc.Root.Children
	if kids[1].Value.Formula != "quantity ** 2" || kids[3].Value.Formula != "round((quantity / 3), 2)" {
		t.Fatalf("formulas %q %q", kids[1].Value.Formula, kids[3].Value.Formula)
	}
	for i, want := range []float64{4, 4, 0.67} {
		if got := resolve(t, kids[i+1].Value, env); got.Num != want {
			t.Errorf("metric %d = %v, want %v", i, got, want)
		}
	}
	if got := resolve(t, kids[4].Text, env); got.Str != "多" {
		t.Errorf("verdict = %v", got)
	}
}

func TestFormulaRefusals(t *testing.T) {
	doc := Parse(lines(`root = Stack([m])`, `m = Metric("x", nope(1))`))
	if doc.Complete() || !hasProblem(doc.Problems, 2, `unknown function "nope"`) {
		t.Fatalf("problems %v", doc.Problems)
	}
	lone := Parse(`root = Text(2 & 1 ? "a" : "b")`)
	if lone.Root != nil || !hasProblem(lone.Dropped, 1, "unexpected") {
		t.Fatalf("lone &: root %v dropped %v", lone.Root, lone.Dropped)
	}
	both := complete(t, `root = Text(2 && 1 ? "a" : "b")`)
	if got := resolve(t, both.Root.Text, both.InitialEnv()); got.Str != "a" {
		t.Fatalf("&& = %v", got)
	}
}

func TestNegativeBasesAndConstants(t *testing.T) {
	doc := complete(t,
		`root = Stack([n, sign, squared, bare, around, euler])`,
		`n = Slider("n", 0, 4, 2)`,
		`sign = Metric("符号", (-1) ** n)`,
		`squared = Metric("平方", 2 * (-2) ** 2)`,
		`bare = Metric("裸", -1 ** n)`,
		`around = Metric("周长", 2 * PI * n)`,
		`euler = Metric("常数", E + pi - PI)`,
	)
	env := doc.InitialEnv()
	for i, want := range []float64{1, 8, -1, 4 * math.Pi, math.E} {
		if got := resolve(t, doc.Root.Children[i+1].Value, env); !near(got.Num, want) {
			t.Errorf("metric %d = %v, want %v", i, got, want)
		}
	}
}

func TestPromptExampleFlowAndTable(t *testing.T) {
	doc := complete(t,
		`title = "调用链与性能对比"`,
		`root = Stack([graph, perf])`,
		`graph = Flow([client, api, worker], [Edge(client, api, "HTTPS"), Edge(api, worker, "RPC", {tone: "accent", flow: "forward"})])`,
		`client = Node("客户端", "发起请求", "accent")`,
		`api = Node("网关", "鉴权限流")`,
		`worker = Node("执行节点", "异步处理", "success", {emphasis: true})`,
		`perf = Table([Col("mode", "模式"), Col("latency", "P95", "number")], [["本地", 42], ["集群", 118]])`,
	)
	if doc.Title != "调用链与性能对比" || !reflect.DeepEqual(types(doc.Root.Children), []Type{TypeFlow, TypeTable}) {
		t.Fatalf("title %q children %v", doc.Title, types(doc.Root.Children))
	}
	flow, table := doc.Root.Children[0], doc.Root.Children[1]
	wantNodes := []FlowNode{
		{ID: "client", Label: "客户端", Detail: "发起请求", Tone: "accent"},
		{ID: "api", Label: "网关", Detail: "鉴权限流"},
		{ID: "worker", Label: "执行节点", Detail: "异步处理", Tone: "success", Emphasis: true},
	}
	if !reflect.DeepEqual(flow.Nodes, wantNodes) || flow.ID != "graph" {
		t.Errorf("flow id %q nodes %+v", flow.ID, flow.Nodes)
	}
	wantEdges := []FlowEdge{
		{Source: "client", Target: "api", Label: "HTTPS"},
		{Source: "api", Target: "worker", Label: "RPC", Tone: "accent", Flow: "forward"},
	}
	if !reflect.DeepEqual(flow.Edges, wantEdges) {
		t.Errorf("edges %+v", flow.Edges)
	}
	if !reflect.DeepEqual(table.Columns, []Column{{Key: "mode", Label: "模式"}, {Key: "latency", Label: "P95", Format: "number"}}) {
		t.Errorf("columns %+v", table.Columns)
	}
	wantRows := [][]Cell{
		{{Value: Prop{Lit: StringValue("本地")}}, {Value: Prop{Lit: NumberValue(42)}}},
		{{Value: Prop{Lit: StringValue("集群")}}, {Value: Prop{Lit: NumberValue(118)}}},
	}
	if !reflect.DeepEqual(table.Rows, wantRows) {
		t.Errorf("rows %+v", table.Rows)
	}
}

var estimate = []string{
	`title = "资源月度估算"`,
	`root = Stack([Row([nodes, price]), total])`,
	`nodes = Slider("节点数", 1, 32, 4, 1, "台")`,
	`price = Number("单价", 120, 0, 10000, 10, "元")`,
	`total = Metric("月度估算", nodes * price, "元", "accent")`,
}

func TestPromptExampleEstimateRecomputes(t *testing.T) {
	doc := complete(t, estimate...)
	row, total := doc.Root.Children[0], doc.Root.Children[1]
	slider, number := row.Children[0], row.Children[1]
	lit := func(f float64) Prop { return Prop{Lit: NumberValue(f)} }
	wantSlider := &Node{Type: TypeSlider, ID: "nodes", Label: "节点数", Min: lit(1), Max: lit(32), Value: lit(4), Step: lit(1), Unit: "台"}
	wantNumber := &Node{Type: TypeNumber, ID: "price", Label: "单价", Value: lit(120), Min: lit(0), Max: lit(10000), Step: lit(10), Unit: "元"}
	if !reflect.DeepEqual(slider, wantSlider) || !reflect.DeepEqual(number, wantNumber) {
		t.Fatalf("slider %+v\nnumber %+v", slider, number)
	}
	if total.Value.Formula != "nodes * price" || total.Unit != "元" || total.Tone.Lit.Str != "accent" {
		t.Fatalf("total %+v", total)
	}
	env := doc.InitialEnv()
	if got := resolve(t, total.Value, env); got.Num != 480 {
		t.Fatalf("initial total = %v", got)
	}
	env.Values["nodes"] = NumberValue(10)
	if got := resolve(t, total.Value, env); got.Num != 1200 {
		t.Fatalf("total after slider = %v", got)
	}
}

func countResolved(n *Node) int {
	if n == nil || n.Type == TypePlaceholder {
		return 0
	}
	c := 1
	for _, child := range n.Children {
		c += countResolved(child)
	}
	return c
}

func TestStreamingEstimateLineByLine(t *testing.T) {
	prev := 0
	for k := 1; k <= len(estimate); k++ {
		doc := Parse(lines(estimate[:k]...) + "\n")
		for _, p := range doc.Problems {
			if !strings.HasPrefix(p.Message, "unknown name ") {
				t.Fatalf("line %d: unexpected problem %v", k, p)
			}
		}
		if len(doc.Dropped) > 0 {
			t.Fatalf("line %d: dropped %v", k, doc.Dropped)
		}
		if k >= 2 && doc.Root == nil {
			t.Fatalf("line %d: no root", k)
		}
		n := countResolved(doc.Root)
		if n < prev {
			t.Fatalf("line %d: tree shrank from %d to %d nodes", k, prev, n)
		}
		prev = n
	}
	if prev != 5 {
		t.Fatalf("final tree has %d nodes, want 5", prev)
	}
	// Every byte prefix, cut mid-token included, parses without panicking and
	// keeps a root once the root line is in.
	full := lines(estimate...)
	rootAt := strings.Index(full, "\nnodes")
	for i := 0; i <= len(full); i++ {
		if doc := Parse(full[:i]); i > rootAt && doc.Root == nil {
			t.Fatalf("prefix %d: no root", i)
		}
	}
}
