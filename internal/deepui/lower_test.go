package deepui

import (
	"reflect"
	"strings"
	"testing"
)

func strP(s string) Prop  { return Prop{Lit: StringValue(s)} }
func numP(f float64) Prop { return Prop{Lit: NumberValue(f)} }

func TestLoweringIDsAndInputs(t *testing.T) {
	doc := complete(t,
		`root = Stack([note, count, pick, send, flag])`,
		`note = Input("备注", "写点什么", "ship it")`,
		`count = Number("数量", 3, 1, 10, 1, "个")`,
		`pick = Choice("模式", [Option("快速", "fast"), Option("精确", "exact")], "fast")`,
		`send = Submit("确认提交")`,
		`flag = Toggle("开关", true)`,
	)
	k := doc.Root.Children
	if k[0].ID != "note" || k[0].Label != "备注" || k[0].PlaceholderText != "写点什么" || !reflect.DeepEqual(k[0].Value, strP("ship it")) {
		t.Errorf("input %+v", k[0])
	}
	if k[1].ID != "count" || !reflect.DeepEqual(k[1].Value, numP(3)) || !reflect.DeepEqual(k[1].Min, numP(1)) || !reflect.DeepEqual(k[1].Max, numP(10)) || k[1].Unit != "个" {
		t.Errorf("number %+v", k[1])
	}
	wantOpts := []Option{{Label: "快速", Value: StringValue("fast")}, {Label: "精确", Value: StringValue("exact")}}
	if k[2].ID != "pick" || !reflect.DeepEqual(k[2].Options, wantOpts) || !reflect.DeepEqual(k[2].Value, strP("fast")) {
		t.Errorf("choice %+v", k[2])
	}
	if k[3].ID != "send" || k[3].Label != "确认提交" || k[4].ID != "flag" {
		t.Errorf("submit %+v toggle %+v", k[3], k[4])
	}
	env := doc.InitialEnv()
	want := map[string]Value{"note": StringValue("ship it"), "count": NumberValue(3), "pick": StringValue("fast"), "flag": BoolValue(true)}
	if !reflect.DeepEqual(env.Values, want) {
		t.Errorf("initial env %v", env.Values)
	}
}

func TestLoweringDisplayComponents(t *testing.T) {
	doc := complete(t,
		`root = Stack([tag, shot, items, refs, table])`,
		`tag = Badge("Live", "good")`,
		`shot = Image("https://example.com/a.png", "架构图")`,
		`items = Steps([Step("准备", "done", "完成"), Step("运行")])`,
		`refs = Sources([Source("文档", "https://example.com/docs")])`,
		`table = Table([Col("svc", "服务"), Col("state", "状态")], [["api", Badge("通过", "good")], ["web", warn]])`,
		`warn = Badge("观察", "warn")`,
	)
	k := doc.Root.Children
	if !reflect.DeepEqual(k[0].Text, strP("Live")) || !reflect.DeepEqual(k[0].Tone, strP("good")) || k[1].Src != "https://example.com/a.png" || k[1].Alt != "架构图" {
		t.Errorf("badge %+v image %+v", k[0], k[1])
	}
	if want := []StepItem{{Label: "准备", Status: strP("done"), Detail: strP("完成")}, {Label: "运行"}}; !reflect.DeepEqual(k[2].StepItems, want) {
		t.Errorf("steps %+v", k[2].StepItems)
	}
	if want := []SourceItem{{"文档", "https://example.com/docs"}}; !reflect.DeepEqual(k[3].SourceItems, want) {
		t.Errorf("sources %+v", k[3].SourceItems)
	}
	badge := func(text, tone string) *Node { return &Node{Type: TypeBadge, Text: strP(text), Tone: strP(tone)} }
	wantRows := [][]Cell{{{Value: strP("api")}, {Badge: badge("通过", "good")}}, {{Value: strP("web")}, {Badge: badge("观察", "warn")}}}
	if !reflect.DeepEqual(k[4].Rows, wantRows) {
		t.Errorf("rows %+v", k[4].Rows)
	}
}

func TestLoweringFlowIDsAndGroups(t *testing.T) {
	doc := complete(t,
		`title = "调用链"`,
		`root = Flow([client, gateway], [link], "链路", {direction: "LR", groups: [{id: "gate", label: "门禁", nodes: [client, gateway]}]})`,
		`client = Node("客户端", "发起请求", "accent")`,
		`gateway = Node("网关", "鉴权", { id: "gw" })`,
		`link = Edge(client, gateway, "HTTPS")`,
	)
	flow := doc.Root
	if doc.Title != "调用链" || flow.Nodes[0].ID != "client" || flow.Nodes[1].ID != "gw" || flow.Direction != "LR" {
		t.Fatalf("flow %+v", flow)
	}
	if e := flow.Edges[0]; e.Source != "client" || e.Target != "gw" || e.Label != "HTTPS" {
		t.Errorf("edge %+v", e)
	}
	if want := []FlowGroup{{ID: "gate", Label: "门禁", Nodes: []string{"client", "gw"}}}; !reflect.DeepEqual(flow.Groups, want) {
		t.Errorf("groups %+v", flow.Groups)
	}
}

func TestLoweringLayouts(t *testing.T) {
	for _, root := range []string{`root = Tabs({ children: [p1, p2] })`, `root = Tabs("方案", [p1, p2])`} {
		doc := complete(t, root, `p1 = Stack([Text("A")], {label: "一"})`, `p2 = Stack([Text("B")], {label: "二"})`)
		if doc.Root.Type != TypeTabs || doc.Root.Children[0].Label != "一" || doc.Root.Children[1].Label != "二" {
			t.Errorf("%s: %+v", root, doc.Root)
		}
	}
	single := complete(t, `root = Stack(body)`, `body = Text("你好")`)
	if got := texts(single.Root.Children); !reflect.DeepEqual(got, []string{"你好"}) {
		t.Errorf("single child %v", got)
	}
	steps := complete(t, `root = Steps(first)`, `first = Step("一")`)
	if !reflect.DeepEqual(steps.Root.StepItems, []StepItem{{Label: "一"}}) {
		t.Errorf("single step %+v", steps.Root.StepItems)
	}
}

func TestLoweringProblems(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"reuse", lines(`root = Stack([a, a])`, `a = Text("A")`), "used more than once"},
		{"cycle", lines(`root = Stack([a])`, `a = Stack([b])`, `b = Stack([a])`), "refers to itself"},
		{"unknown component", lines(`root = Stack([x])`, `x = Widget("nope")`), "unknown component Widget"},
		{"not a list", lines(`root = Stack(body)`, `body = 1 + 1`), `"body" is not a list`},
		{"chart as value", lines(`root = Stack([bars, total])`, `bars = Chart("bar", ["A"], [Series("收入", [1])])`, `total = Metric("合计", bars)`), "cannot be used as a value"},
		{"too many args", `root = Text("a", "muted", 3)`, "takes at most 2 arguments"},
		{"unknown prop", `root = Text("a", {colour: "red"})`, `no property "colour"`},
	}
	for _, c := range cases {
		doc := Parse(c.src)
		if doc.Complete() || !hasProblem(doc.Problems, 0, c.want) {
			t.Errorf("%s: problems %v", c.name, doc.Problems)
		}
	}
	for _, src := range []string{`root = Table(["v"], [[1e]])`, `root = Metric("m", 1e999)`, `root = Text(` + strings.Repeat("(", 120) + "1" + strings.Repeat(")", 120) + ")"} {
		if doc := Parse(src); doc.Root != nil || len(doc.Dropped) == 0 {
			t.Errorf("%.40s: root %v dropped %v", src, doc.Root, doc.Dropped)
		}
	}
	if doc := Parse(`root = Text("` + strings.Repeat("a", 300000) + `")`); doc.Root != nil || len(doc.Problems) == 0 {
		t.Error("oversized source should be refused")
	}
}

func TestLoweringLetsAndLiterals(t *testing.T) {
	doc := complete(t, `root = Metric("总计", total)`, `total = round(1 / 3, 2)`)
	if doc.Root.Type != TypeMetric || !reflect.DeepEqual(doc.Lets, map[string]string{"total": "round((1 / 3), 2)"}) {
		t.Fatalf("root %v lets %v", doc.Root.Type, doc.Lets)
	}
	if got := resolve(t, doc.Root.Value, doc.InitialEnv()); got.Num != 0.33 {
		t.Fatalf("total = %v", got)
	}
	inline := complete(t, `root = Stack([caption])`, `caption = Text(greeting)`, `greeting = "你好"`, `orphan = Metric("无人引用", 1)`)
	if got := texts(inline.Root.Children); !reflect.DeepEqual(got, []string{"你好"}) {
		t.Fatalf("inline %v", got)
	}
	nums := complete(t, `root = Stack([quantity, half])`, `quantity = Slider("数量", 1, 10., 2)`, `half = Metric("一半", .5)`)
	if !reflect.DeepEqual(nums.Root.Children[0].Max, numP(10)) || !reflect.DeepEqual(nums.Root.Children[1].Value, numP(0.5)) {
		t.Fatalf("10. and .5: %+v", nums.Root.Children)
	}
}

func TestLoweringItemShorthandsAndReuse(t *testing.T) {
	doc := complete(t,
		`root = Stack([table, quantity, Chart("bar", ["a", "b"], [s]), Chart("line", ["a", "b"], [s])])`,
		`table = Table(["方案", "耗时"], [["A", 1]])`,
		`quantity = Slider("q", 0, 10, 1)`,
		`s = Series("收入", [1, quantity])`,
	)
	k := doc.Root.Children
	if want := []Column{{Key: "c0", Label: "方案"}, {Key: "c1", Label: "耗时"}}; !reflect.DeepEqual(k[0].Columns, want) {
		t.Errorf("columns %+v", k[0].Columns)
	}
	want := []Series{{Name: "收入", Values: []Prop{numP(1), {Formula: "quantity"}}}}
	if !reflect.DeepEqual(k[2].Series, want) || !reflect.DeepEqual(k[3].Series, want) {
		t.Errorf("series %+v %+v", k[2].Series, k[3].Series)
	}
	opts := complete(t, `root = Options([Option({label: "生成脚本", value: "输出用例"})])`)
	if want := []Option{{Label: "生成脚本", Description: "输出用例"}}; !reflect.DeepEqual(opts.Root.Options, want) {
		t.Errorf("options %+v", opts.Root.Options)
	}
	choice := complete(t, `root = Choice("方案", [Option({label: "A", value: "a"}), "B"], "a")`)
	if want := []Option{{Label: "A", Value: StringValue("a")}, {Label: "B"}}; !reflect.DeepEqual(choice.Root.Options, want) {
		t.Errorf("choice %+v", choice.Root.Options)
	}
}

func TestLoweringMathScatterAndNamedIDs(t *testing.T) {
	math := complete(t, `config = {id: "plot", mathPoints: [{id: "a", x: 0, y: 1}], domain: [-1, 1]}`, `root = Math(config)`)
	if math.Root.Type != TypeMath || math.Root.ID != "plot" || !reflect.DeepEqual(math.Root.Raw["domain"], []any{-1.0, 1.0}) {
		t.Fatalf("math %+v", math.Root)
	}
	points := complete(t, `root = Stack([plot, read])`, `pts = [{id: "a", x: 3, y: 1}]`, `plot = Math({id: "plot", mathPoints: pts})`, `read = Metric("x", aX)`)
	if got := resolve(t, points.Root.Children[1].Value, points.InitialEnv()); got.Num != 3 {
		t.Fatalf("aX = %v", got)
	}
	curve := complete(t, `root = Math({ id: "p", mathPoints: [{ id: "a", x: 1, y: 1 }], curves: [{ expression: "slope * x + aX" }] })`, `slope = 2 + 1`)
	if curve.Lets["slope"] != "2 + 1" {
		t.Fatalf("curve lets %v", curve.Lets)
	}
	named := complete(t, `root = Stack([q, total])`, `myId = "qty"`, `q = Slider("N", 0, 10, 1, {id: myId})`, `total = Metric("合计", qty * 2)`)
	if named.Root.Children[0].ID != "qty" || resolve(t, named.Root.Children[1].Value, named.InitialEnv()).Num != 2 {
		t.Fatalf("named id %+v", named.Root.Children)
	}
	charts := complete(t, `root = Stack([plot, bars])`, `plot = Chart("scatter", { data: [{ day: 1, cost: 2 }], xKey: "day", yKey: "cost" })`, `bars = Chart("bar", ["A"], [Series("收入", [1])])`)
	plot, bars := charts.Root.Children[0], charts.Root.Children[1]
	if plot.ID != "plot" || plot.Kind != "scatter" || bars.ID != "" || !reflect.DeepEqual(plot.Data, []map[string]Value{{"day": NumberValue(1), "cost": NumberValue(2)}}) {
		t.Fatalf("scatter %+v bars %+v", plot, bars)
	}
}

func TestURLSurvivesUnclosedQuoteAbove(t *testing.T) {
	doc := Parse(lines(`a = Text("unclosed`, `root = Sources([Source("Docs", "https://example.com/docs")])`))
	if doc.Root == nil || doc.Root.SourceItems[0].URL != "https://example.com/docs" {
		t.Fatalf("root %+v", doc.Root)
	}
}
