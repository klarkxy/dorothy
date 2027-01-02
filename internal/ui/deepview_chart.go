package ui

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"

	"dorothy/internal/deepui"
)

type resolvedSeries struct {
	name   string
	typ    string
	values []float64
}

func chartSeriesPalette(colors palette) []ui.Color {
	tones := dvTonesFor(colors)
	slate := ui.Hex("#5c6f82")
	if colors.Dark {
		slate = ui.Hex("#88a2bd")
	}
	return []ui.Color{
		colors.Accent,
		colors.Success,
		colors.Text2,
		slate,
		tones.warn,
		colors.Danger,
	}
}

func renderDeepChart(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	kind := strings.ToLower(strings.TrimSpace(node.Kind))
	if kind == "" {
		kind = "bar"
	}

	cats := make([]string, len(node.Categories))
	for i, v := range node.Categories {
		cats[i] = v.String()
	}

	series := make([]resolvedSeries, 0, len(node.Series))
	maxLen := len(cats)
	for _, s := range node.Series {
		vals := make([]float64, len(s.Values))
		for i, prop := range s.Values {
			vals[i] = resolveFloat(prop, env, math.NaN())
		}
		if len(vals) > maxLen {
			maxLen = len(vals)
		}
		series = append(series, resolvedSeries{
			name:   s.Name,
			typ:    strings.ToLower(strings.TrimSpace(s.Type)),
			values: vals,
		})
	}
	for len(cats) < maxLen {
		cats = append(cats, fmt.Sprintf("%d", len(cats)+1))
	}

	hasTarget := node.Target.IsSet()
	targetVal := resolveFloat(node.Target, env, 0)
	caption := ""
	if node.Caption.IsSet() {
		caption = resolveString(node.Caption, env)
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		// Legend for multi-series Cartesian charts.
		if len(series) > 1 && kind != "donut" && kind != "sparkline" {
			pal := chartSeriesPalette(colors)
			ui.Row(c).FillWidth().Wrap().Gap(10).Children(func() {
				for si, s := range series {
					name := s.name
					if name == "" {
						name = fmt.Sprintf("系列 %d", si+1)
					}
					ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
						uiDot(c, pal[si%len(pal)], 7)
						ui.Text(c, name).FontSize(11).TextColor(colors.Text2).NoWrap()
					})
				}
			})
		}

		switch kind {
		case "donut":
			renderDeepDonutChart(c, cats, series, node.Unit, colors)
		case "hbar":
			renderDeepHBarChart(c, cats, series, node.Unit, colors)
		case "sparkline":
			renderDeepSparklineChart(c, series, colors)
		case "scatter":
			renderDeepScatterChart(c, node, colors)
		case "waterfall":
			renderDeepWaterfallChart(c, cats, series, node.Unit, colors)
		case "line", "area":
			renderDeepLineAreaChart(c, kind == "area", node.Stacked, cats, series, node.Unit, hasTarget, targetVal, node.Annotations, colors)
		case "histogram":
			renderDeepBarChart(c, true, false, cats, series, node.Unit, hasTarget, targetVal, node.Annotations, colors)
		default: // "bar"
			renderDeepBarChart(c, false, node.Stacked, cats, series, node.Unit, hasTarget, targetVal, node.Annotations, colors)
		}

		if caption != "" {
			ui.Text(c, caption).FontSize(11.5).LineHeight(1.4).TextColor(colors.Text3)
		}
	})
}

// --- Vertical Bar & Histogram ---

func renderDeepBarChart(c *ui.Context, histogram, stacked bool, cats []string, series []resolvedSeries, unit string, hasTarget bool, targetVal float64, annotations []deepui.Annotation, colors palette) {
	if len(series) == 0 || len(cats) == 0 {
		return
	}
	pal := chartSeriesPalette(colors)

	// Compute Y extent.
	lo, hi := 0.0, 0.0
	if stacked && len(series) > 1 {
		raw := make([][]float64, len(series))
		for si, s := range series {
			raw[si] = s.values
		}
		st := chart.Stack(raw, chart.StackStandard)
		for _, ss := range st {
			for _, seg := range ss {
				lo = min(lo, seg.Lo)
				hi = max(hi, seg.Hi)
			}
		}
	} else {
		for _, s := range series {
			for _, v := range s.values {
				if !math.IsNaN(v) {
					lo = min(lo, v)
					hi = max(hi, v)
				}
			}
		}
	}
	if hasTarget {
		lo = min(lo, targetVal)
		hi = max(hi, targetVal)
	}
	if lo == hi {
		hi = lo + 1
	}

	yScale := chart.NewLinear(lo, hi).Nice(3)
	yTicks := compactLinearTicks(yScale, 3)

	// For single-series bars, highlight the maximum bar in brass (matches dv-estimate.html).
	maxIdx := 0
	if len(series) == 1 && !histogram {
		best := math.Inf(-1)
		for i, v := range series[0].values {
			if !math.IsNaN(v) && v > best {
				best = v
				maxIdx = i
			}
		}
	}

	// Pre-shape Y ticks to measure left gutter cleanly.
	axisFont := ui.Font{Family: fontUI, Size: 10.5, Features: "tnum"}
	valFont := ui.Font{Family: fontUI, Size: 10, Features: "tnum"}
	yLayouts := make([]*ui.TextLayout, len(yTicks))
	leftGutter := float32(28)
	for i, tk := range yTicks {
		tl := ui.ShapeText(formatCompactTick(tk.Value), axisFont, 0)
		w, _ := tl.Size()
		if w+10 > leftGutter {
			leftGutter = w + 10
		}
		yLayouts[i] = tl
	}

	showTopValues := len(series) == 1 && len(cats) <= 5 && !histogram && !categoriesHaveNumbers(cats)

	ui.Box(c).FillWidth().Height(140).Draw(func(p *ui.Painter, r ui.Rect) {
		padTop := float32(14)
		if showTopValues {
			padTop = 20
		}
		padBottom := float32(24)
		padRight := float32(6)
		plot := ui.Rect{
			X: r.X + leftGutter,
			Y: r.Y + padTop,
			W: max(20, r.W-leftGutter-padRight),
			H: max(20, r.H-padTop-padBottom),
		}

		// Gridlines + Y-axis labels.
		for i, tk := range yTicks {
			py := chart.Y(plot, tk.At)
			p.Line(plot.X, py, plot.X+plot.W, py, 1, colors.Line)
			tl := yLayouts[i]
			tw, th := tl.Size()
			p.TextLayout(tl, plot.X-tw-6, py-th/2, colors.Text3)
		}

		innerPad := float32(0.32)
		outerPad := float32(0.18)
		if histogram {
			innerPad = 0.08
			outerPad = 0.06
		}
		band := chart.NewBand(cats...).Padding(innerPad, outerPad)

		// Bars.
		if stacked && len(series) > 1 {
			raw := make([][]float64, len(series))
			for si, s := range series {
				raw[si] = s.values
			}
			st := chart.Stack(raw, chart.StackStandard)
			for si, ss := range st {
				col := pal[si%len(pal)]
				for i := 0; i < len(cats) && i < len(ss); i++ {
					seg := ss[i]
					if seg.Hi == seg.Lo {
						continue
					}
					bx := band.Band(i)
					by := yScale.Span(seg.Lo, seg.Hi)
					rect := plotSpanRect(plot, bx, by)
					rad := [4]float32{}
					if si == len(st)-1 {
						rad = [4]float32{3, 3, 0, 0}
					}
					p.FillRadii(rect, rad, col)
				}
			}
		} else {
			ns := len(series)
			for i := 0; i < len(cats); i++ {
				bx := band.Band(i)
				bw := bx.Hi - bx.Lo
				subGap := float32(0)
				if ns > 1 {
					subGap = bw * 0.08
				}
				subW := (bw - subGap*float32(ns-1)) / float32(ns)
				for si, s := range series {
					if i >= len(s.values) || math.IsNaN(s.values[i]) {
						continue
					}
					v := s.values[i]
					sx0 := bx.Lo + float32(si)*(subW+subGap)
					sx := chart.Span{Lo: sx0, Hi: sx0 + subW}
					by := yScale.Span(0, v)
					rect := plotSpanRect(plot, sx, by)
					// Cap bar pixel width gently for 2-3 sparse bars so they stay elegant.
					if ns == 1 && !histogram && rect.W > 58 {
						cx := rect.X + rect.W/2
						rect.W = 58
						rect.X = cx - 29
					}
					col := pal[si%len(pal)]
					if ns == 1 && !histogram && i != maxIdx {
						col = colors.Text3.Alpha(0.55)
					}
					rad := [4]float32{3, 3, 0, 0}
					if v < 0 {
						rad = [4]float32{0, 0, 3, 3}
					}
					if histogram {
						rad = [4]float32{2, 2, 0, 0}
					}
					p.FillRadii(rect, rad, col)

					if showTopValues {
						lbl := formatGroupedFloat(v)
						vtl := ui.ShapeText(lbl, valFont, 0)
						vw, vh := vtl.Size()
						vx := rect.X + rect.W/2 - vw/2
						vx = clampF32(vx, plot.X, plot.X+plot.W-vw)
						vy := rect.Y - vh - 3
						if v < 0 {
							vy = rect.Y + rect.H + 2
						}
						p.TextLayout(vtl, vx, vy, colors.Text2)
					}
				}
			}
		}

		// Target / annotation reference lines.
		drawChartTarget(p, plot, yScale, hasTarget, targetVal, annotations, colors)

		// X-axis category labels with automatic overlap avoidance.
		drawCategoryAxisLabels(p, plot, band, cats, axisFont, colors.Text3)
	})
}

// --- Horizontal Bar ---

func renderDeepHBarChart(c *ui.Context, cats []string, series []resolvedSeries, unit string, colors palette) {
	if len(series) == 0 || len(cats) == 0 {
		return
	}
	s := series[0]
	maxVal := 0.0
	maxIdx := 0
	for i := 0; i < len(cats) && i < len(s.values); i++ {
		v := s.values[i]
		if !math.IsNaN(v) && math.Abs(v) > maxVal {
			maxVal = math.Abs(v)
			maxIdx = i
		}
	}
	if maxVal <= 0 {
		maxVal = 1
	}

	ui.Column(c).FillWidth().Gap(7).Children(func() {
		for i, cat := range cats {
			v := 0.0
			if i < len(s.values) && !math.IsNaN(s.values[i]) {
				v = s.values[i]
			}
			pct := float32(max(0, min(1, math.Abs(v)/maxVal))) * 100
			barCol := colors.Text3.Alpha(0.55)
			if i == maxIdx {
				barCol = colors.Accent
			}
			valStr := formatGroupedFloat(v)
			if unit != "" {
				valStr += " " + unit
			}
			ui.Column(c).FillWidth().Gap(3).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, cat).FontSize(11.5).TextColor(colors.Text2).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…")
					ui.Text(c, valStr).FontSize(11.5).FontWeight(500).TextColor(colors.Text).FontFeatures("tnum").NoWrap()
				})
				ui.Box(c).FillWidth().Height(8).Radius(4).Background(colors.Surface2).Clip().Children(func() {
					if pct > 0 {
						ui.Box(c).FillHeight().WidthPercent(pct).Radius(4).Background(barCol)
					}
				})
			})
		}
	})
}

// --- Line & Area ---

func renderDeepLineAreaChart(c *ui.Context, isArea, stacked bool, cats []string, series []resolvedSeries, unit string, hasTarget bool, targetVal float64, annotations []deepui.Annotation, colors palette) {
	if len(series) == 0 || len(cats) == 0 {
		return
	}
	pal := chartSeriesPalette(colors)

	lo, hi := math.Inf(1), math.Inf(-1)
	if isArea {
		lo = 0
	}
	var stackedSegs [][]chart.Segment
	if isArea && stacked && len(series) > 1 {
		raw := make([][]float64, len(series))
		for si, s := range series {
			raw[si] = s.values
		}
		stackedSegs = chart.Stack(raw, chart.StackStandard)
		for _, ss := range stackedSegs {
			for _, seg := range ss {
				lo = min(lo, seg.Lo)
				hi = max(hi, seg.Hi)
			}
		}
	} else {
		for _, s := range series {
			for _, v := range s.values {
				if !math.IsNaN(v) {
					lo = min(lo, v)
					hi = max(hi, v)
				}
			}
		}
	}
	if hasTarget {
		lo = min(lo, targetVal)
		hi = max(hi, targetVal)
	}
	if math.IsInf(lo, 0) || math.IsInf(hi, 0) {
		lo, hi = 0, 1
	}
	if lo == hi {
		lo -= 1
		hi += 1
	}

	yScale := chart.NewLinear(lo, hi).Nice(3)
	yTicks := compactLinearTicks(yScale, 3)

	axisFont := ui.Font{Family: fontUI, Size: 10.5, Features: "tnum"}
	yLayouts := make([]*ui.TextLayout, len(yTicks))
	leftGutter := float32(28)
	for i, tk := range yTicks {
		tl := ui.ShapeText(formatCompactTick(tk.Value), axisFont, 0)
		w, _ := tl.Size()
		if w+10 > leftGutter {
			leftGutter = w + 10
		}
		yLayouts[i] = tl
	}

	ui.Box(c).FillWidth().Height(144).Draw(func(p *ui.Painter, r ui.Rect) {
		plot := ui.Rect{
			X: r.X + leftGutter,
			Y: r.Y + 12,
			W: max(20, r.W-leftGutter-10),
			H: max(20, r.H-36),
		}

		for i, tk := range yTicks {
			py := chart.Y(plot, tk.At)
			p.Line(plot.X, py, plot.X+plot.W, py, 1, colors.Line)
			tl := yLayouts[i]
			tw, th := tl.Size()
			p.TextLayout(tl, plot.X-tw-6, py-th/2, colors.Text3)
		}

		n := len(cats)
		xs := make([]float32, n)
		for i := range n {
			if n == 1 {
				xs[i] = 0.5
			} else {
				xs[i] = float32(i) / float32(n-1)
			}
		}

		curveMode := chart.CurveMonotone
		if n < 3 {
			curveMode = chart.CurveLinear
		}

		for si, s := range series {
			col := pal[si%len(pal)]
			ys := make([]float32, n)
			var lowYs []float32
			if stackedSegs != nil {
				lowYs = make([]float32, n)
				for i := range n {
					if i < len(stackedSegs[si]) {
						lowYs[i] = yScale.At(stackedSegs[si][i].Lo)
						ys[i] = yScale.At(stackedSegs[si][i].Hi)
					} else {
						lowYs[i] = float32(math.NaN())
						ys[i] = float32(math.NaN())
					}
				}
			} else {
				for i := range n {
					if i < len(s.values) && !math.IsNaN(s.values[i]) {
						ys[i] = yScale.At(s.values[i])
					} else {
						ys[i] = float32(math.NaN())
					}
				}
			}

			if isArea {
				base := lowYs
				if base == nil {
					base = make([]float32, n)
					z := yScale.At(max(0, yScale.Lo))
					for i := range base {
						base[i] = z
					}
				}
				areaPath := chart.Area(plot, xs, base, ys, curveMode)
				p.FillPath(areaPath, col.Alpha(0.16))
			}

			linePath := chart.Line(plot, xs, ys, curveMode)
			p.StrokePath(linePath, 2, col)

			if n <= 12 {
				for i := range n {
					if math.IsNaN(float64(ys[i])) {
						continue
					}
					px := chart.X(plot, xs[i])
					py := chart.Y(plot, ys[i])
					p.Fill(ui.Rect{X: px - 3, Y: py - 3, W: 6, H: 6}, colors.Surface, 3)
					p.Stroke(ui.Rect{X: px - 3, Y: py - 3, W: 6, H: 6}, col, 3, 1.5)
				}
			}
		}

		drawChartTarget(p, plot, yScale, hasTarget, targetVal, annotations, colors)

		// X-axis point labels with stride decimation.
		drawPointAxisLabels(p, plot, xs, cats, axisFont, colors.Text3)
	})
}

// --- Donut ---

func renderDeepDonutChart(c *ui.Context, cats []string, series []resolvedSeries, unit string, colors palette) {
	if len(series) == 0 {
		return
	}
	pal := chartSeriesPalette(colors)
	vals := series[0].values
	total := 0.0
	for _, v := range vals {
		if !math.IsNaN(v) && v > 0 {
			total += v
		}
	}
	if total <= 0 {
		return
	}
	slices := chart.Pie(vals, 0.03)
	totalStr := formatCompactTick(total)

	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
		ui.Box(c).Size(116, 116).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
			cx, cy := r.X+r.W/2, r.Y+r.H/2
			outer := min(r.W, r.H)/2 - 3
			inner := outer * 0.58
			for i, sl := range slices {
				if i >= len(vals) || math.IsNaN(vals[i]) || vals[i] <= 0 {
					continue
				}
				p.FillPath(chart.Sector(cx, cy, inner, outer, sl), pal[i%len(pal)])
			}
			tl := ui.ShapeText(totalStr, ui.Font{Family: fontUI, Size: 13.5, Weight: 600, Features: "tnum"}, 0)
			tw, th := tl.Size()
			p.TextLayout(tl, cx-tw/2, cy-th/2, colors.Text)
		})

		ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
			for i, v := range vals {
				if math.IsNaN(v) || v <= 0 {
					continue
				}
				lbl := fmt.Sprintf("#%d", i+1)
				if i < len(cats) && cats[i] != "" {
					lbl = cats[i]
				}
				pct := v / total * 100
				valTxt := formatGroupedFloat(v)
				if unit != "" {
					valTxt += unit
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
					uiDot(c, pal[i%len(pal)], 7)
					ui.Text(c, lbl).FontSize(11.5).TextColor(colors.Text).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…")
					ui.Text(c, fmt.Sprintf("%s (%.0f%%)", valTxt, pct)).
						FontSize(11).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						NoWrap()
				})
			}
		})
	})
}

// --- Sparkline ---

func renderDeepSparklineChart(c *ui.Context, series []resolvedSeries, colors palette) {
	if len(series) == 0 || len(series[0].values) < 2 {
		return
	}
	vals := series[0].values
	ui.Box(c).FillWidth().Height(36).Draw(func(p *ui.Painter, r ui.Rect) {
		drawMiniSparkline(p, r, vals, colors.Accent)
	})
}

func drawMiniSparkline(p *ui.Painter, r ui.Rect, vals []float64, accent ui.Color) {
	if len(vals) < 2 || r.W <= 2 || r.H <= 2 {
		return
	}
	lo, hi := chart.Extent(vals...)
	if lo == hi {
		lo -= 1
		hi += 1
	}
	yScale := chart.NewLinear(lo, hi)
	inner := ui.Rect{X: r.X + 2, Y: r.Y + 3, W: r.W - 4, H: r.H - 6}
	xs := make([]float32, len(vals))
	ys := make([]float32, len(vals))
	for i, v := range vals {
		xs[i] = float32(i) / float32(len(vals)-1)
		if math.IsNaN(v) {
			ys[i] = float32(math.NaN())
		} else {
			ys[i] = yScale.At(v)
		}
	}
	curveMode := chart.CurveMonotone
	if len(vals) < 3 {
		curveMode = chart.CurveLinear
	}
	p.FillPath(chart.Area(inner, xs, nil, ys, curveMode), accent.Alpha(0.14))
	p.StrokePath(chart.Line(inner, xs, ys, curveMode), 1.6, accent)
	last := len(vals) - 1
	if !math.IsNaN(float64(ys[last])) {
		px := chart.X(inner, xs[last])
		py := chart.Y(inner, ys[last])
		p.Fill(ui.Rect{X: px - 2.2, Y: py - 2.2, W: 4.4, H: 4.4}, accent, 2.2)
	}
}

// --- Waterfall ---

func renderDeepWaterfallChart(c *ui.Context, cats []string, series []resolvedSeries, unit string, colors palette) {
	if len(series) == 0 || len(cats) == 0 {
		return
	}
	vals := series[0].values
	n := min(len(cats), len(vals))
	if n == 0 {
		return
	}

	type wfBar struct {
		lo, hi float64
		delta  float64
		total  bool
	}
	bars := make([]wfBar, n)
	running := 0.0
	minY, maxY := 0.0, 0.0
	for i := 0; i < n; i++ {
		v := vals[i]
		if math.IsNaN(v) {
			v = 0
		}
		if i == 0 {
			bars[i] = wfBar{lo: 0, hi: v, delta: v, total: true}
			running = v
		} else {
			next := running + v
			bars[i] = wfBar{lo: running, hi: next, delta: v}
			running = next
		}
		minY = min(minY, bars[i].lo, bars[i].hi)
		maxY = max(maxY, bars[i].lo, bars[i].hi)
	}
	if minY == maxY {
		maxY = minY + 1
	}

	yScale := chart.NewLinear(minY, maxY).Nice(3)
	yTicks := compactLinearTicks(yScale, 3)
	axisFont := ui.Font{Family: fontUI, Size: 10.5, Features: "tnum"}
	yLayouts := make([]*ui.TextLayout, len(yTicks))
	leftGutter := float32(28)
	for i, tk := range yTicks {
		tl := ui.ShapeText(formatCompactTick(tk.Value), axisFont, 0)
		w, _ := tl.Size()
		if w+10 > leftGutter {
			leftGutter = w + 10
		}
		yLayouts[i] = tl
	}

	ui.Box(c).FillWidth().Height(140).Draw(func(p *ui.Painter, r ui.Rect) {
		plot := ui.Rect{
			X: r.X + leftGutter,
			Y: r.Y + 14,
			W: max(20, r.W-leftGutter-8),
			H: max(20, r.H-38),
		}
		for i, tk := range yTicks {
			py := chart.Y(plot, tk.At)
			p.Line(plot.X, py, plot.X+plot.W, py, 1, colors.Line)
			tl := yLayouts[i]
			tw, th := tl.Size()
			p.TextLayout(tl, plot.X-tw-6, py-th/2, colors.Text3)
		}

		band := chart.NewBand(cats[:n]...).Padding(0.3, 0.14)
		for i, b := range bars {
			bx := band.Band(i)
			by := yScale.Span(b.lo, b.hi)
			rect := plotSpanRect(plot, bx, by)
			if rect.H < 2 {
				rect.H = 2
			}
			col := colors.Success
			if b.total {
				col = colors.Accent
			} else if b.delta < 0 {
				col = colors.Danger
			}
			p.Fill(rect, col, 3)

			// Dashed connector to next bar.
			if i+1 < n {
				nbx := band.Band(i + 1)
				cy := chart.Y(plot, yScale.At(b.hi))
				var conn ui.Path
				conn.Dash(0, 3, 2)
				conn.MoveTo(chart.X(plot, bx.Hi), cy).LineTo(chart.X(plot, nbx.Lo), cy)
				p.StrokePath(&conn, 1, colors.LineStrong)
			}
		}

		drawCategoryAxisLabels(p, plot, band, cats[:n], axisFont, colors.Text3)
	})
}

// --- Scatter ---

func renderDeepScatterChart(c *ui.Context, node *deepui.Node, colors palette) {
	if len(node.Data) == 0 || node.XKey == "" || node.YKey == "" {
		return
	}
	pal := chartSeriesPalette(colors)

	type pt struct {
		x, y  float64
		group string
	}
	var pts []pt
	groupSet := map[string]int{}
	var groupNames []string
	xsRaw, ysRaw := make([]float64, 0, len(node.Data)), make([]float64, 0, len(node.Data))
	for _, row := range node.Data {
		xv, okX := row[node.XKey]
		yv, okY := row[node.YKey]
		if !okX || !okY || xv.Kind != deepui.ValNumber || yv.Kind != deepui.ValNumber {
			continue
		}
		grp := ""
		if node.ColorKey != "" {
			grp = row[node.ColorKey].String()
		}
		if _, seen := groupSet[grp]; !seen {
			groupSet[grp] = len(groupNames)
			groupNames = append(groupNames, grp)
		}
		pts = append(pts, pt{x: xv.Num, y: yv.Num, group: grp})
		xsRaw = append(xsRaw, xv.Num)
		ysRaw = append(ysRaw, yv.Num)
	}
	if len(pts) == 0 {
		return
	}

	xLo, xHi := chart.Extent(xsRaw...)
	yLo, yHi := chart.Extent(ysRaw...)
	if xLo == xHi {
		xLo -= 1
		xHi += 1
	}
	if yLo == yHi {
		yLo -= 1
		yHi += 1
	}
	xScale := chart.NewLinear(xLo, xHi).Nice(4)
	yScale := chart.NewLinear(yLo, yHi).Nice(3)
	xTicks := compactLinearTicks(xScale, 4)
	yTicks := compactLinearTicks(yScale, 3)

	axisFont := ui.Font{Family: fontUI, Size: 10.5, Features: "tnum"}
	yLayouts := make([]*ui.TextLayout, len(yTicks))
	leftGutter := float32(28)
	for i, tk := range yTicks {
		tl := ui.ShapeText(formatCompactTick(tk.Value), axisFont, 0)
		w, _ := tl.Size()
		if w+10 > leftGutter {
			leftGutter = w + 10
		}
		yLayouts[i] = tl
	}

	ui.Column(c).FillWidth().Gap(6).Children(func() {
		if len(groupNames) > 1 {
			slices.Sort(groupNames)
			for i, g := range groupNames {
				groupSet[g] = i
			}
			ui.Row(c).FillWidth().Wrap().Gap(10).Children(func() {
				for gi, g := range groupNames {
					ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
						uiDot(c, pal[gi%len(pal)], 7)
						ui.Text(c, g).FontSize(11).TextColor(colors.Text2).NoWrap()
					})
				}
			})
		}

		ui.Box(c).FillWidth().Height(150).Draw(func(p *ui.Painter, r ui.Rect) {
			plot := ui.Rect{
				X: r.X + leftGutter,
				Y: r.Y + 12,
				W: max(20, r.W-leftGutter-12),
				H: max(20, r.H-36),
			}
			for i, tk := range yTicks {
				py := chart.Y(plot, tk.At)
				p.Line(plot.X, py, plot.X+plot.W, py, 1, colors.Line)
				tl := yLayouts[i]
				tw, th := tl.Size()
				p.TextLayout(tl, plot.X-tw-6, py-th/2, colors.Text3)
			}
			for _, tk := range xTicks {
				px := chart.X(plot, tk.At)
				p.Line(px, plot.Y, px, plot.Y+plot.H, 1, colors.Line.Alpha(0.6))
				tl := ui.ShapeText(formatCompactTick(tk.Value), axisFont, 0)
				tw, _ := tl.Size()
				tx := clampF32(px-tw/2, plot.X, plot.X+plot.W-tw)
				p.TextLayout(tl, tx, plot.Y+plot.H+6, colors.Text3)
			}

			for _, pt := range pts {
				px := chart.X(plot, xScale.At(pt.x))
				py := chart.Y(plot, yScale.At(pt.y))
				col := pal[groupSet[pt.group]%len(pal)]
				p.Fill(ui.Rect{X: px - 4, Y: py - 4, W: 8, H: 8}, col.Alpha(0.85), 4)
				p.Stroke(ui.Rect{X: px - 4, Y: py - 4, W: 8, H: 8}, colors.Surface, 4, 1)
			}
		})
	})
}

// --- Shared chart drawing helpers ---

func plotSpanRect(plot ui.Rect, xSpan, ySpan chart.Span) ui.Rect {
	x0, x1 := min(xSpan.Lo, xSpan.Hi), max(xSpan.Lo, xSpan.Hi)
	y0, y1 := min(ySpan.Lo, ySpan.Hi), max(ySpan.Lo, ySpan.Hi)
	px0 := chart.X(plot, x0)
	px1 := chart.X(plot, x1)
	pyTop := chart.Y(plot, y1)
	pyBot := chart.Y(plot, y0)
	return ui.Rect{X: px0, Y: pyTop, W: max(1, px1-px0), H: max(1, pyBot-pyTop)}
}

func drawChartTarget(p *ui.Painter, plot ui.Rect, yScale chart.Linear, hasTarget bool, targetVal float64, annotations []deepui.Annotation, colors palette) {
	labelFont := ui.Font{Family: fontUI, Size: 9.5, Weight: 500}
	drawRef := func(val float64, lbl string) {
		f := yScale.At(val)
		if f < -0.05 || f > 1.05 {
			return
		}
		py := chart.Y(plot, f)
		var line ui.Path
		line.Dash(0, 4, 3)
		line.MoveTo(plot.X, py).LineTo(plot.X+plot.W, py)
		p.StrokePath(&line, 1.2, colors.Accent.Alpha(0.75))
		if lbl != "" {
			tl := ui.ShapeText(lbl, labelFont, 0)
			tw, th := tl.Size()
			bx := plot.X + plot.W - tw - 6
			by := py - th - 3
			if by < plot.Y {
				by = py + 3
			}
			p.Fill(ui.Rect{X: bx - 3, Y: by - 1, W: tw + 6, H: th + 2}, colors.Surface.Alpha(0.92), 3)
			p.TextLayout(tl, bx, by, colors.Accent)
		}
	}
	if hasTarget {
		drawRef(targetVal, "目标 "+formatCompactTick(targetVal))
	}
	for _, a := range annotations {
		if a.Value != nil {
			drawRef(*a.Value, a.Label)
		}
	}
}

func drawCategoryAxisLabels(p *ui.Painter, plot ui.Rect, band chart.Band, cats []string, font ui.Font, col ui.Color) {
	if len(cats) == 0 {
		return
	}
	step := labelStride(plot.W, cats, font)
	for i := 0; i < len(cats); i += step {
		tl := ui.ShapeText(cats[i], font, 0)
		tw, _ := tl.Size()
		cx := chart.X(plot, band.At(i))
		tx := clampF32(cx-tw/2, plot.X, plot.X+plot.W-tw)
		p.TextLayout(tl, tx, plot.Y+plot.H+6, col)
	}
}

func drawPointAxisLabels(p *ui.Painter, plot ui.Rect, xs []float32, cats []string, font ui.Font, col ui.Color) {
	if len(cats) == 0 {
		return
	}
	step := labelStride(plot.W, cats, font)
	for i := 0; i < len(cats); i += step {
		tl := ui.ShapeText(cats[i], font, 0)
		tw, _ := tl.Size()
		cx := chart.X(plot, xs[i])
		tx := clampF32(cx-tw/2, plot.X, plot.X+plot.W-tw)
		p.TextLayout(tl, tx, plot.Y+plot.H+6, col)
	}
}

func labelStride(availW float32, labels []string, font ui.Font) int {
	if len(labels) <= 1 || availW <= 0 {
		return 1
	}
	maxW := float32(0)
	for _, s := range labels {
		tl := ui.ShapeText(s, font, 0)
		w, _ := tl.Size()
		if w > maxW {
			maxW = w
		}
	}
	needed := (maxW + 8) * float32(len(labels))
	if needed <= availW {
		return 1
	}
	return max(1, int(math.Ceil(float64(needed/availW))))
}

func compactLinearTicks(s chart.Linear, count int) []chart.Tick {
	tks := s.Ticks(count)
	if len(tks) <= 4 {
		return tks
	}
	// Keep evenly spaced ticks including endpoints to stay calm at 140px height.
	out := []chart.Tick{tks[0]}
	mid := tks[len(tks)/2]
	out = append(out, mid, tks[len(tks)-1])
	return out
}

func formatCompactTick(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	abs := math.Abs(v)
	sign := ""
	if v < 0 {
		sign = "-"
	}
	switch {
	case abs >= 1e9:
		return sign + trimDotZero(fmt.Sprintf("%.1fB", abs/1e9))
	case abs >= 1e6:
		return sign + trimDotZero(fmt.Sprintf("%.1fM", abs/1e6))
	case abs >= 1e3:
		return sign + trimDotZero(fmt.Sprintf("%.1fk", abs/1e3))
	default:
		return formatGroupedFloat(v)
	}
}

func trimDotZero(s string) string {
	s = strings.ReplaceAll(s, ".0k", "k")
	s = strings.ReplaceAll(s, ".0M", "M")
	s = strings.ReplaceAll(s, ".0B", "B")
	return s
}

func categoriesHaveNumbers(cats []string) bool {
	for _, cat := range cats {
		for _, r := range cat {
			if unicode.IsDigit(r) {
				return true
			}
		}
	}
	return false
}

func clampF32(v, lo, hi float32) float32 {
	if hi < lo {
		return lo
	}
	return max(lo, min(hi, v))
}
