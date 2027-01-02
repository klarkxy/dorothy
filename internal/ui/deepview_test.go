package ui

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
)

func renderDeepTestFrame(c *ui.Context, dark bool, body func(colors palette)) {
	colors := paletteFor(dark)
	ui.Themed(c, buildDorothyTheme(dark, 14, "")).Fill().Background(colors.Canvas).Children(func() {
		ui.Column(c).Fill().Padding(16, 18).Gap(12).Children(func() {
			body(colors)
		})
	})
}

func TestDeepViewOptionsFillDraftNeverAutoSend(t *testing.T) {
	src := strings.Join([]string{
		`title = "静安寺附近 · 12月23日一晚"`,
		`root = Stack([tbl, tip, opts])`,
		`tbl = Table([Col("hotel", "酒店"), Col("price", "每晚", "currency", "CNY")], [["静安瑞吉", 1280], ["璞丽", 1650]], { highlightRows: [0] })`,
		`tip = Callout("优先安静与书桌。")`,
		`opts = Options(["就订静安瑞吉", "换成璞丽", "再找找便宜点的"])`,
	}, "\n")

	store := newDeepViewStore()
	var filled []string

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICard(c, store, "card-opt", src, false, colors, func(draft string) {
				filled = append(filled, draft)
			})
		})
	}, 460, 780)
	defer tt.Frame()

	if !tt.HasText("静安瑞吉") || !tt.HasText("¥1,280") {
		t.Fatalf("expected formatted table values; texts=%v", tt.Texts())
	}

	if err := tt.Click("换成璞丽"); err != nil {
		t.Fatalf("click option button: %v", err)
	}
	if len(filled) != 1 || filled[0] != "换成璞丽" {
		t.Fatalf("expected onFillDraft called once with option label, got %v", filled)
	}
}

func TestDeepViewReactiveFormulasAndControls(t *testing.T) {
	src := strings.Join([]string{
		`title = "资源估算"`,
		`root = Stack([nodes, price, express, tier, summary, send])`,
		`nodes = Slider("节点数", 1, 10, 2, 1, "台")`,
		`price = Number("单价", 100, 50, 500, 50, "元")`,
		`express = Toggle("加急交付", false)`,
		`tier = Choice("规格", [Option("标准", 1), Option("高配", 2)], 1)`,
		`cost = nodes * price * tier + (express ? 200 : 0)`,
		`summary = Metric("月费合计", cost, "元", "accent")`,
		`send = Submit("填入配置")`,
	}, "\n")

	store := newDeepViewStore()
	var drafts []string

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICard(c, store, "card-calc", src, false, colors, func(s string) {
				drafts = append(drafts, s)
			})
		})
	}, 460, 780)
	defer tt.Frame()

	// Initial: 2 * 100 * 1 + 0 = 200
	if !tt.HasText("200") {
		t.Fatalf("expected initial formula metric 200; texts=%v", tt.Texts())
	}

	// 1. Update slider via store (simulating drag/input) -> 4 * 100 * 1 = 400
	store.setValue("card-calc", "nodes", deepui.NumberValue(4))
	tt.Frame()
	if !tt.HasText("400") {
		t.Fatalf("expected recomputed metric 400 after slider update; texts=%v", tt.Texts())
	}

	// 2. Click Number '+' stepper button -> price becomes 150 -> 4 * 150 * 1 = 600
	if err := tt.Click("单价 增加"); err != nil {
		t.Fatalf("click number increment: %v", err)
	}
	if !tt.HasText("600") {
		t.Fatalf("expected recomputed metric 600 after number increment; texts=%v", tt.Texts())
	}

	// 3. Click Choice option "高配" (value 2) -> 4 * 150 * 2 = 1,200
	if err := tt.Click("高配"); err != nil {
		t.Fatalf("click choice 高配: %v", err)
	}
	if !tt.HasText("1,200") {
		t.Fatalf("expected recomputed metric 1,200 after choice change; texts=%v", tt.Texts())
	}

	// 4. Click Toggle "加急交付" -> +200 -> 1,400
	if err := tt.Click("加急交付"); err != nil {
		t.Fatalf("click toggle 加急交付: %v", err)
	}
	if !tt.HasText("1,400") {
		t.Fatalf("expected recomputed metric 1,400 after toggle on; texts=%v", tt.Texts())
	}

	// 5. Click Submit -> formats bound inputs and calls onFillDraft
	if err := tt.Click("填入配置"); err != nil {
		t.Fatalf("click submit: %v", err)
	}
	if len(drafts) != 1 {
		t.Fatalf("expected 1 draft fill from Submit, got %v", drafts)
	}
	for _, want := range []string{"节点数：4 台", "单价：150 元", "加急交付：开启", "规格：高配"} {
		if !strings.Contains(drafts[0], want) {
			t.Fatalf("expected submit summary to contain %q, got:\n%s", want, drafts[0])
		}
	}
}

func TestDeepViewTabsSwitching(t *testing.T) {
	src := strings.Join([]string{
		`title = "对比方案"`,
		`root = Tabs({ children: [p1, p2] })`,
		`p1 = Stack([Text("方案一说明")], { label: "保守方案" })`,
		`p2 = Stack([Text("方案二详细内容")], { label: "进取方案" })`,
	}, "\n")

	store := newDeepViewStore()
	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICard(c, store, "card-tabs", src, false, colors, nil)
		})
	}, 460, 480)
	defer tt.Frame()

	if !tt.HasText("方案一说明") || tt.HasText("方案二详细内容") {
		t.Fatalf("expected first tab active initially; texts=%v", tt.Texts())
	}
	if err := tt.Click("进取方案"); err != nil {
		t.Fatalf("click second tab: %v", err)
	}
	if !tt.HasText("方案二详细内容") || tt.HasText("方案一说明") {
		t.Fatalf("expected second tab visible after switch; texts=%v", tt.Texts())
	}
}

func TestDeepViewStreamingPlaceholdersAndFallbacks(t *testing.T) {
	store := newDeepViewStore()
	src := "title = \"正在生成\"\nroot = Stack([a, b])\na = Metric(\"已完成\", 3, \"项\")"
	streaming := true

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICard(c, store, "card-stream", src, streaming, colors, nil)
		})
	}, 460, 480)
	defer tt.Frame()

	if !tt.HasText("已完成") {
		t.Fatalf("expected resolved child during streaming; texts=%v", tt.Texts())
	}

	// Empty / rootless while streaming -> skeleton, no panic.
	src = `title = "加载中"`
	tt.Frame()

	// Finished with broken source -> quiet mono code fallback so content is never lost.
	streaming = false
	src = `not valid deepui syntax {{`
	tt.Frame()
	if !tt.HasText("not valid deepui syntax {{") {
		t.Fatalf("expected fallback mono preview for invalid finished source; texts=%v", tt.Texts())
	}

	// Math & Map render quiet read-only notice cards.
	src = `root = Stack([Math({ id: "m", mathPoints: [{ id: "p", x: 1, y: 2 }] }), Map({ id: "mp", locations: [{ name: "上海" }] })])`
	tt.Frame()
	if !tt.HasText("暂不支持数学坐标系交互，原始数据如下") || !tt.HasText("暂不支持地图交互，原始数据如下") {
		t.Fatalf("expected quiet read-only notice cards for Math and Map; texts=%v", tt.Texts())
	}
}

func TestDeepViewCopyMarkdownTable(t *testing.T) {
	src := strings.Join([]string{
		`title = "酒店与费用"`,
		`root = Stack([tbl, ch])`,
		`tbl = Table([Col("name", "酒店"), Col("tag", "标签"), Col("cost", "每晚", "currency", "CNY")], [["静安瑞吉", Badge("高层静区", "good"), 1280], ["璞丽", Badge("园景", "good"), 1650]])`,
		`ch = Chart("bar", ["住宿", "高铁"], [Series("费用", [2560, 1000])], "元")`,
	}, "\n")

	store := newDeepViewStore()
	var hookedCopy string
	store.onCopy = func(s string) { hookedCopy = s }

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICard(c, store, "card-md", src, false, colors, nil)
		})
	}, 460, 680)
	defer tt.Frame()

	if err := tt.Click("复制为 Markdown 表格"); err != nil {
		t.Fatalf("click copy markdown button: %v", err)
	}

	wantSubstrings := []string{
		"| 酒店 | 标签 | 每晚 |",
		"| --- | --- | --- |",
		"| 静安瑞吉 | 高层静区 | ¥1,280 |",
		"| 璞丽 | 园景 | ¥1,650 |",
		"| 项目 | 费用 (元) |",
		"| 住宿 | 2,560 |",
		"| 高铁 | 1,000 |",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(hookedCopy, want) {
			t.Fatalf("expected Markdown output to contain %q, got:\n%s", want, hookedCopy)
		}
		if !strings.Contains(tt.Clipboard(), want) {
			t.Fatalf("expected clipboard to contain %q, got:\n%s", want, tt.Clipboard())
		}
	}
}

func TestDeepViewAllChartsFlowAndDarkMode(t *testing.T) {
	chartKinds := []string{
		`Chart("bar", ["A", "B", "C"], [Series("S1", [10, 30, 20]), Series("S2", [5, 15, 10])], "次", "分组柱图", { target: 25 })`,
		`Chart("bar", ["A", "B"], [Series("S1", [10, 20]), Series("S2", [5, 15])], "", "堆叠柱图", { stacked: true })`,
		`Chart("hbar", ["静安", "徐汇", "黄浦"], [Series("评分", [4.9, 4.6, 4.3])], "分")`,
		`Chart("line", ["周一", "周二", "周三", "周四"], [Series("耗时", [12, 9, 14, 7])], "ms")`,
		`Chart("area", ["Q1", "Q2", "Q3", "Q4"], [Series("收入", [100, 140, 120, 180])], "万")`,
		`Chart("donut", ["住宿", "交通", "餐饮"], [Series("支出", [2560, 1000, 400])], "元")`,
		`Chart("sparkline", ["1", "2", "3", "4", "5"], [Series("趋势", [3, 5, 4, 7, 9])])`,
		`Chart("histogram", ["0-10", "10-20", "20-30"], [Series("频次", [4, 12, 6])])`,
		`Chart("waterfall", ["期初", "新增", "流失", "结余"], [Series("变化", [100, 40, -25, 15])])`,
		`Chart("scatter", { data: [{ day: 1, cost: 120, grp: "A" }, { day: 2, cost: 210, grp: "B" }, { day: 3, cost: 180, grp: "A" }], xKey: "day", yKey: "cost", colorKey: "grp" })`,
	}

	for _, dark := range []bool{false, true} {
		for idx, chExpr := range chartKinds {
			src := "title = \"图表测试\"\nroot = " + chExpr
			store := newDeepViewStore()
			img := ui.Render(func(c *ui.Context) {
				renderDeepTestFrame(c, dark, func(colors palette) {
					renderDeepUICard(c, store, "ch", src, false, colors, nil)
				})
			}, 460, 420, 1)
			if img.Bounds().Dx() != 460 || img.Bounds().Dy() != 420 {
				t.Fatalf("chart %d (dark=%v): unexpected rendered bounds %v", idx, dark, img.Bounds())
			}
		}
	}

	// Progress variants, collapsible Steps, Sources, Image, Input, and cyclic LR Flow with Groups.
	kitchenSink := strings.Join([]string{
		`title = "综合组件"`,
		`root = Stack([pBar, pSeg, pRing, st, refs, img, note, fl])`,
		`pBar = Progress("进度", 72, "accent")`,
		`pSeg = Progress("占比", { segments: [{ label: "完成", value: 60, tone: "good" }, { label: "待办", value: 40, tone: "warn" }] })`,
		`pRing = Progress("达成率", 84, { variant: "ring" })`,
		`st = Steps([Step("一", "done", "ok", "10:00"), Step("二", "active", "run", "10:05"), Step("三", "blocked", "err", "10:08"), Step("四", "pending")], { collapsible: true })`,
		`refs = Sources([Source("Dorothy Docs", "https://example.com/docs")], { numbered: true })`,
		`img = Image("/nonexistent/chart.png", "示例架构图", "图注说明")`,
		`note = Input("补充说明", "输入备注", "默认备注")`,
		`fl = Flow([a, b], [Edge(a, b, "请求"), Edge(b, a, "重试", { style: "dashed" })], "LR 循环图", { direction: "LR", groups: [{ id: "g1", label: "核心链路", nodes: [a, b] }] })`,
		`a = Node("入口", "API", "accent")`,
		`b = Node("执行器", "Worker", "good")`,
	}, "\n")

	store := newDeepViewStore()
	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, true, func(colors palette) {
			renderDeepUICard(c, store, "sink", kitchenSink, false, colors, nil)
		})
	}, 460, 1200)
	defer tt.Frame()

	if !tt.HasText("展开全部 4 步") {
		t.Fatalf("expected collapsible steps toggle; texts=%v", tt.Texts())
	}
	if err := tt.Click("展开全部 4 步"); err != nil {
		t.Fatalf("expand steps: %v", err)
	}
	if !tt.HasText("四") {
		t.Fatalf("expected 4th step visible after expanding; texts=%v", tt.Texts())
	}
}

// TestDeepViewRenderEvidencePNGs renders the 3 real 460x780 PNG evidence screenshots
// (dv-table.png, dv-estimate.png, dv-flow.png) on lightPalette.Canvas. Set
// DOROTHY_RENDER_EVIDENCE_DIR to persist them into the evidence directory.
func TestDeepViewRenderEvidencePNGs(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"))
	if outDir == "" {
		outDir = t.TempDir()
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir evidence dir: %v", err)
	}

	renderChatMock := func(userPrompt, leadText string, body func(c *ui.Context, colors palette), footerMeta string, filename string) {
		t.Helper()
		img := ui.Render(func(c *ui.Context) {
			colors := lightPalette
			ui.Themed(c, buildDorothyTheme(false, 14, "")).Fill().Background(colors.Canvas).Children(func() {
				ui.Column(c).Fill().Padding(20, 18).Gap(16).Children(func() {
					// User bubble matching views.go SpeakerMaster styling.
					ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
						ui.Column(c).
							MaxWidth(360).
							Padding(9, 13).
							Radius(14, 14, 4, 14).
							Background(colors.Bubble).
							Children(func() {
								ui.Text(c, userPrompt).FontSize(13.5).LineHeight(1.6).TextColor(colors.Text)
							})
					})

					// Dorothy reply column.
					ui.Column(c).FillWidth().Gap(10).Children(func() {
						ui.Text(c, leadText).FontSize(13.5).LineHeight(1.6).TextColor(colors.Text)
						body(c, colors)
						if footerMeta != "" {
							ui.Text(c, footerMeta).FontSize(11.5).TextColor(colors.Text3)
						}
					})
				})
			})
		}, 460, 780, 1)

		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("encode %s: %v", filename, err)
		}
		path := filepath.Join(outDir, filename)
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("decode %s: %v", filename, err)
		}
		if cfg.Width != 460 || cfg.Height != 780 {
			t.Fatalf("unexpected dimensions for %s: %dx%d", filename, cfg.Width, cfg.Height)
		}
	}

	// 1. dv-table.png (matches dv-table.html)
	tableSrc := strings.Join([]string{
		`title = "静安寺附近 · 12月23日一晚"`,
		`root = Stack([tbl, tip, opts])`,
		`tbl = Table([Col("hotel", "酒店"), Col("metro", "到地铁"), Col("quiet", "安静"), Col("price", "每晚", "currency", "CNY")], [["静安瑞吉", "3 分钟", Badge("高层静区", "good"), 1280], ["璞丽", "6 分钟", Badge("园景", "good"), 1650], ["静安香格里拉", "1 分钟", Badge("临街", "warn"), 1150]], { highlightRows: [0] })`,
		`tip = Callout("香格里拉最近也最便宜，但你说过怕吵，临街房我不推荐。")`,
		`opts = Options(["就订静安瑞吉", "换成璞丽", "再找找便宜点的"])`,
	}, "\n")
	tableStore := newDeepViewStore()
	renderChatMock(
		"下周三去上海，帮我在静安寺附近挑个酒店，按我平时的习惯来。",
		"按你的习惯筛了三家：安静、离地铁近、有像样的书桌。第一家最合适。",
		func(c *ui.Context, colors palette) {
			renderDeepUICard(c, tableStore, "ev-table", tableSrc, false, colors, nil)
		},
		"点选项只会填进输入框，你确认后再发。",
		"dv-table.png",
	)

	// 2. dv-estimate.png (matches dv-estimate.html)
	estSrc := strings.Join([]string{
		`title = "上海出差预算"`,
		`root = Stack([controls, metrics, ch])`,
		`nights = Slider("住几晚", 1, 5, 2, 1, "晚")`,
		`price = Number("每晚房价", 1280, 600, 3000, 100, "元")`,
		`controls = Row([nights, price])`,
		`stay = nights * price`,
		`meals = nights * 200`,
		`total = stay + 1000 + meals`,
		`diffPct = round((total - 4500) / 4500 * 100)`,
		`m1 = Metric("合计", total, "元", "accent", { deltaLabel: "住宿 + 交通 + 餐" })`,
		`m2 = Metric("比上次", diffPct, "%", { deltaLabel: "10 月那趟 4,500 元", deltaTone: "good" })`,
		`metrics = Row([m1, m2])`,
		`ch = Chart("bar", ["住宿", "高铁", "餐"], [Series("费用", [stay, 1000, meals])], "元")`,
	}, "\n")
	stepsSrc := strings.Join([]string{
		`title = "出差安排"`,
		`root = Steps([Step("订酒店", "done", "静安瑞吉 · 已确认", "今天"), Step("订高铁", "active", "G7 次 15:00 出发，等你确认座位", "12/22"), Step("出发前提醒带充电器", "pending", "", "12/23 13:00")])`,
	}, "\n")
	estStore := newDeepViewStore()
	renderChatMock(
		"这趟出差大概要花多少？",
		"按两晚估的，拖一下滑块可以改晚数，下面跟着变。",
		func(c *ui.Context, colors palette) {
			renderDeepUICard(c, estStore, "ev-est", estSrc, false, colors, nil)
			renderDeepUICard(c, estStore, "ev-steps", stepsSrc, false, colors, nil)
		},
		"",
		"dv-estimate.png",
	)

	// 3. dv-flow.png (matches dv-flow.html)
	flowSrc := strings.Join([]string{
		`title = "提醒的路线"`,
		`root = Stack([fl, note])`,
		`u = Node("你", "对话里吩咐")`,
		`dot = Node("Dorothy", "dorothy reminder add", "accent")`,
		`sched = Node("调度器", "每秒检查一次")`,
		`notify = Node("系统通知 + 对话卡片", "窗口不在前台也能叫到你", "good")`,
		`e1 = Edge(u, dot, "「明天 9 点提醒我」")`,
		`e2 = Edge(dot, sched, "写入提醒表")`,
		`e3 = Edge(sched, notify, "到点", { style: "dashed", flow: "forward", tone: "accent" })`,
		`e4 = Edge(notify, u, "你点「知道了」")`,
		`fl = Flow([u, dot, sched, notify], [e1, e2, e3, e4])`,
		`note = Callout("你现在有 1 条待提醒：12月23日 15:00 出差。", "good")`,
	}, "\n")
	flowStore := newDeepViewStore()
	renderChatMock(
		"提醒到底是怎么送到我这的？",
		"一条提醒走四步，任何一步我都会留痕：",
		func(c *ui.Context, colors palette) {
			renderDeepUICard(c, flowStore, "ev-flow", flowSrc, false, colors, nil)
		},
		"",
		"dv-flow.png",
	)
}
