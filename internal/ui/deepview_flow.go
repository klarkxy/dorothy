package ui

import (
	"math"
	"strings"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
)

type flowNodeLayout struct {
	node      deepui.FlowNode
	layer     int
	order     int
	w, h      float32
	x, y      float32 // top-left in canvas-local coordinates
	titleTL   *ui.TextLayout
	detailTL  *ui.TextLayout
	titleW    float32
	titleH    float32
	detailW   float32
	detailH   float32
}

type flowEdgeInfo struct {
	edge   deepui.FlowEdge
	isBack bool
}

type flowLayoutPlan struct {
	lr        bool
	nodes     map[string]*flowNodeLayout
	nodeOrder []*flowNodeLayout
	layers    [][]*flowNodeLayout
	edges     []flowEdgeInfo
	hasBack   bool
	height    float32
}

func renderDeepFlow(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	if len(node.Nodes) == 0 {
		return
	}
	lr := strings.EqualFold(strings.TrimSpace(node.Direction), "LR")
	plan := buildFlowPlan(node.Nodes, node.Edges, lr)

	caption := ""
	if node.Caption.IsSet() {
		caption = resolveString(node.Caption, env)
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		ui.Box(c).FillWidth().Height(plan.height).Draw(func(p *ui.Painter, r ui.Rect) {
			layoutFlowPositions(plan, r.W, r.H)
			drawFlowDiagram(p, r, plan, node.Groups, colors)
		})
		if caption != "" {
			ui.Text(c, caption).FontSize(11.5).LineHeight(1.4).TextColor(colors.Text3)
		}
	})
}

func buildFlowPlan(nodes []deepui.FlowNode, edges []deepui.FlowEdge, lr bool) *flowLayoutPlan {
	titleFont := ui.Font{Family: fontUI, Size: 12, Weight: 500}
	detailFont := ui.Font{Family: fontUI, Size: 10.5}

	plan := &flowLayoutPlan{
		lr:    lr,
		nodes: make(map[string]*flowNodeLayout, len(nodes)),
	}

	for _, n := range nodes {
		if n.ID == "" {
			continue
		}
		nl := &flowNodeLayout{node: n}
		nl.titleTL = ui.ShapeText(n.Label, titleFont, 0)
		nl.titleW, nl.titleH = nl.titleTL.Size()
		if strings.TrimSpace(n.Detail) != "" {
			nl.detailTL = ui.ShapeText(n.Detail, detailFont, 0)
			nl.detailW, nl.detailH = nl.detailTL.Size()
			nl.h = 44
		} else {
			nl.h = 34
		}
		textW := max(nl.titleW, nl.detailW)
		nl.w = max(92, textW+26)
		plan.nodes[n.ID] = nl
		plan.nodeOrder = append(plan.nodeOrder, nl)
	}

	// Build adjacency and in-degree maps for valid edges.
	adj := make(map[string][]int, len(plan.nodes))
	inDeg := make(map[string]int, len(plan.nodes))
	validEdges := make([]flowEdgeInfo, 0, len(edges))
	for _, e := range edges {
		if plan.nodes[e.Source] == nil || plan.nodes[e.Target] == nil {
			continue
		}
		idx := len(validEdges)
		validEdges = append(validEdges, flowEdgeInfo{edge: e})
		adj[e.Source] = append(adj[e.Source], idx)
		inDeg[e.Target]++
	}

	// Cycle-safe DFS to classify back-edges.
	// 0 = unvisited, 1 = visiting (on stack), 2 = done.
	state := make(map[string]int, len(plan.nodes))
	var dfs func(id string)
	dfs = func(id string) {
		state[id] = 1
		for _, ei := range adj[id] {
			dst := validEdges[ei].edge.Target
			switch state[dst] {
			case 1:
				validEdges[ei].isBack = true
				plan.hasBack = true
			case 0:
				dfs(dst)
			}
		}
		state[id] = 2
	}
	// Visit roots (inDeg == 0) first, then remaining nodes in declaration order.
	for _, nl := range plan.nodeOrder {
		if inDeg[nl.node.ID] == 0 && state[nl.node.ID] == 0 {
			dfs(nl.node.ID)
		}
	}
	for _, nl := range plan.nodeOrder {
		if state[nl.node.ID] == 0 {
			dfs(nl.node.ID)
		}
	}
	plan.edges = validEdges

	// Longest-path topological layer assignment on forward edges only.
	// Capped at len(nodeOrder) iterations so it terminates unconditionally.
	maxLayer := 0
	for iter := 0; iter < len(plan.nodeOrder); iter++ {
		changed := false
		for _, ei := range plan.edges {
			if ei.isBack || ei.edge.Source == ei.edge.Target {
				continue
			}
			src := plan.nodes[ei.edge.Source]
			dst := plan.nodes[ei.edge.Target]
			if dst.layer < src.layer+1 {
				dst.layer = src.layer + 1
				if dst.layer > maxLayer {
					maxLayer = dst.layer
				}
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	plan.layers = make([][]*flowNodeLayout, maxLayer+1)
	for _, nl := range plan.nodeOrder {
		nl.order = len(plan.layers[nl.layer])
		plan.layers[nl.layer] = append(plan.layers[nl.layer], nl)
	}

	// Compute deterministic canvas height.
	if lr {
		maxNodesInCol := 1
		colH := float32(0)
		for _, layer := range plan.layers {
			if len(layer) > maxNodesInCol {
				maxNodesInCol = len(layer)
			}
			h := float32(16)
			for i, nl := range layer {
				h += nl.h
				if i > 0 {
					h += 24
				}
			}
			if h > colH {
				colH = h
			}
		}
		extra := float32(16)
		if plan.hasBack {
			extra += 36
		}
		plan.height = max(120, colH+extra)
	} else {
		const layerGap = float32(34)
		totalH := float32(12)
		for li, layer := range plan.layers {
			rowH := float32(34)
			for _, nl := range layer {
				if nl.h > rowH {
					rowH = nl.h
				}
			}
			totalH += rowH
			if li < len(plan.layers)-1 {
				totalH += layerGap
			}
		}
		totalH += 12
		plan.height = max(90, totalH)
	}

	return plan
}

func layoutFlowPositions(plan *flowLayoutPlan, w, h float32) {
	if len(plan.layers) == 0 || w <= 20 {
		return
	}

	if plan.lr {
		padX := float32(10)
		padTop := float32(12)
		padBottom := float32(12)
		if plan.hasBack {
			padBottom = 42
		}
		availW := max(60, w-2*padX)
		availH := max(40, h-padTop-padBottom)
		numCols := len(plan.layers)
		colGap := float32(28)
		if numCols <= 1 {
			colGap = 0
		}
		maxNodeW := (availW - colGap*float32(numCols-1)) / float32(max(1, numCols))
		maxNodeW = max(72, min(150, maxNodeW))
		totalW := maxNodeW*float32(numCols) + colGap*float32(numCols-1)
		startX := (w - totalW) / 2

		for ci, layer := range plan.layers {
			colH := float32(0)
			for i, nl := range layer {
				colH += nl.h
				if i > 0 {
					colH += 20
				}
			}
			y := padTop + max(0, (availH-colH)/2)
			for _, nl := range layer {
				nl.w = min(nl.w, maxNodeW)
				if nl.w < min(92, maxNodeW) {
					nl.w = min(92, maxNodeW)
				}
				nl.x = startX + float32(ci)*(maxNodeW+colGap) + (maxNodeW-nl.w)/2
				nl.y = y
				y += nl.h + 20
			}
		}
		return
	}

	// Top-to-Bottom layout.
	const layerGap = float32(34)
	const nodeGap = float32(10)

	// Center column horizontally; if there is a back-edge, leave comfortable left gutter
	// for the curved return rail and its label, matching dv-flow.html.
	leftMargin := float32(12)
	rightMargin := float32(12)
	if plan.hasBack {
		leftMargin = min(98, w*0.26)
	}
	usableW := max(120, w-leftMargin-rightMargin)

	// Measure uniform clean width for single-node chains so stacked nodes align crisply.
	singleW := float32(178)
	for _, layer := range plan.layers {
		if len(layer) == 1 {
			if layer[0].w > singleW {
				singleW = layer[0].w
			}
		}
	}
	singleW = min(singleW, min(220, usableW))

	y := float32(8)
	for _, layer := range plan.layers {
		rowH := float32(34)
		for _, nl := range layer {
			if nl.h > rowH {
				rowH = nl.h
			}
		}
		if len(layer) == 1 {
			nl := layer[0]
			nl.w = singleW
			if plan.hasBack {
				// Place cleanly centered in the canvas when room permits, otherwise inside usableW.
				centeredX := (w - nl.w) / 2
				if centeredX < leftMargin {
					centeredX = leftMargin + (usableW-nl.w)/2
				}
				nl.x = centeredX
			} else {
				nl.x = (w - nl.w) / 2
			}
			nl.y = y
		} else {
			n := len(layer)
			slotW := (usableW - nodeGap*float32(n-1)) / float32(n)
			slotW = max(64, slotW)
			totalW := slotW*float32(n) + nodeGap*float32(n-1)
			startX := leftMargin + max(0, (usableW-totalW)/2)
			for i, nl := range layer {
				nl.w = slotW
				nl.x = startX + float32(i)*(slotW+nodeGap)
				nl.y = y + (rowH-nl.h)/2
			}
		}
		y += rowH + layerGap
	}
}

func drawFlowDiagram(p *ui.Painter, r ui.Rect, plan *flowLayoutPlan, groups []deepui.FlowGroup, colors palette) {
	tones := dvTonesFor(colors)
	edgeFont := ui.Font{Family: fontUI, Size: 10}
	groupFont := ui.Font{Family: fontUI, Size: 10, Weight: 500}

	// 1. Optional group frames behind edges and nodes.
	for _, g := range groups {
		var gx0, gy0, gx1, gy1 float32
		found := false
		for _, nid := range g.Nodes {
			nl := plan.nodes[nid]
			if nl == nil {
				continue
			}
			if !found {
				gx0, gy0 = nl.x, nl.y
				gx1, gy1 = nl.x+nl.w, nl.y+nl.h
				found = true
			} else {
				gx0 = min(gx0, nl.x)
				gy0 = min(gy0, nl.y)
				gx1 = max(gx1, nl.x+nl.w)
				gy1 = max(gy1, nl.y+nl.h)
			}
		}
		if !found {
			continue
		}
		gr := ui.Rect{
			X: r.X + gx0 - 10,
			Y: r.Y + gy0 - 20,
			W: (gx1 - gx0) + 20,
			H: (gy1 - gy0) + 30,
		}
		p.Fill(gr, colors.Canvas.Alpha(0.75), 10)
		p.StrokeDashed(gr, colors.LineStrong, 10, 1)
		if g.Label != "" {
			tl := ui.ShapeText(g.Label, groupFont, 0)
			p.TextLayout(tl, gr.X+8, gr.Y+4, colors.Text3)
		}
	}

	// 2. Edges + arrowheads + haloed labels.
	backIdx := 0
	for _, ei := range plan.edges {
		src := plan.nodes[ei.edge.Source]
		dst := plan.nodes[ei.edge.Target]
		if src == nil || dst == nil {
			continue
		}

		edgeColor := colors.Text3
		tone := strings.ToLower(strings.TrimSpace(ei.edge.Tone))
		dashed := strings.EqualFold(ei.edge.Style, "dashed") || strings.EqualFold(ei.edge.Flow, "forward")
		switch {
		case tone == "accent" || strings.EqualFold(ei.edge.Flow, "forward"):
			edgeColor = colors.Accent
		case tone == "good" || tone == "success":
			edgeColor = colors.Success
		case tone == "warn" || tone == "warning":
			edgeColor = tones.warn
		case tone == "bad" || tone == "danger":
			edgeColor = colors.Danger
		}
		strokeW := float32(1.25)
		if ei.edge.Width != nil && *ei.edge.Width > 0 {
			strokeW = clampF32(float32(*ei.edge.Width), 1, 3)
		}

		var path ui.Path
		if dashed {
			path.Dash(0, 4, 3)
		}

		var tipX, tipY, dirX, dirY float32
		var labelX, labelY float32
		var labelAlignLeft bool

		if plan.lr {
			if ei.isBack {
				x0, y0 := r.X+src.x+src.w/2, r.Y+src.y+src.h
				x1, y1 := r.X+dst.x+dst.w/2, r.Y+dst.y+dst.h
				dropY := r.Y + r.H - 16 - float32(backIdx)*10
				backIdx++
				path.MoveTo(x0, y0).CubeTo(x0, dropY, x1, dropY, x1, y1+2)
				tipX, tipY, dirX, dirY = x1, y1+1, 0, -1
				labelX, labelY = (x0+x1)/2, dropY-6
			} else {
				x0, y0 := r.X+src.x+src.w, r.Y+src.y+src.h/2
				x1, y1 := r.X+dst.x, r.Y+dst.y+dst.h/2
				midX := (x0 + x1) / 2
				path.MoveTo(x0, y0).CubeTo(midX, y0, midX, y1, x1-2, y1)
				tipX, tipY, dirX, dirY = x1-1, y1, 1, 0
				labelX, labelY = midX, (y0+y1)/2
			}
		} else {
			if ei.isBack {
				// Smooth left-side return curve matching dv-flow.html.
				x0, y0 := r.X+src.x, r.Y+src.y+src.h/2
				x1, y1 := r.X+dst.x, r.Y+dst.y+dst.h/2
				railOffset := float32(52) + float32(backIdx)*16
				backIdx++
				ctrlX := max(r.X+14, min(x0, x1)-railOffset)
				path.MoveTo(x0, y0).CubeTo(ctrlX, y0, ctrlX, y1, x1-2, y1)
				tipX, tipY, dirX, dirY = x1-1, y1, 1, 0
				// Cubic midpoint at t=0.5: x = 0.25*x0 + 0.75*ctrlX
				curveMidX := 0.125*x0 + 0.375*ctrlX + 0.375*ctrlX + 0.125*(x1-2)
				labelX = curveMidX
				labelY = (y0 + y1) / 2
			} else {
				x0, y0 := r.X+src.x+src.w/2, r.Y+src.y+src.h
				x1, y1 := r.X+dst.x+dst.w/2, r.Y+dst.y
				if math.Abs(float64(x1-x0)) < 2 {
					path.MoveTo(x0, y0).LineTo(x1, y1-2)
					tipX, tipY, dirX, dirY = x1, y1-1, 0, 1
					labelX = x0 + 8
					labelY = (y0 + y1) / 2
					labelAlignLeft = true
				} else {
					midY := (y0 + y1) / 2
					path.MoveTo(x0, y0).CubeTo(x0, midY, x1, midY, x1, y1-2)
					tipX, tipY, dirX, dirY = x1, y1-1, 0, 1
					labelX = (x0 + x1) / 2
					labelY = midY
				}
			}
		}

		p.StrokePath(&path, strokeW, edgeColor)
		drawArrowHead(p, tipX, tipY, dirX, dirY, edgeColor)

		if strings.TrimSpace(ei.edge.Label) != "" {
			tl := ui.ShapeText(ei.edge.Label, edgeFont, 0)
			tw, th := tl.Size()
			lx := labelX - tw/2
			if labelAlignLeft {
				lx = labelX
			}
			// Keep label cleanly inside the canvas bounds.
			lx = clampF32(lx, r.X+4, r.X+r.W-tw-4)
			ly := clampF32(labelY-th/2, r.Y+2, r.Y+r.H-th-2)
			p.Fill(ui.Rect{X: lx - 4, Y: ly - 1.5, W: tw + 8, H: th + 3}, colors.Surface, 4)
			p.TextLayout(tl, lx, ly, colors.Text2)
		}
	}

	// 3. Nodes on top of edges.
	for _, nl := range plan.nodeOrder {
		box := ui.Rect{X: r.X + nl.x, Y: r.Y + nl.y, W: nl.w, H: nl.h}
		fillCol := colors.Surface
		strokeCol := colors.LineStrong
		strokeW := float32(1.1)

		tone := strings.ToLower(strings.TrimSpace(nl.node.Tone))
		switch {
		case nl.node.Emphasis || tone == "accent" || tone == "info":
			fillCol = colors.AccentSoft
			strokeCol = colors.Accent
			strokeW = 1.25
		case tone == "good" || tone == "success":
			fillCol = colors.Surface
			strokeCol = colors.Success
			strokeW = 1.25
		case tone == "warn" || tone == "warning":
			fillCol = tones.warnSoft
			strokeCol = tones.warn
			strokeW = 1.25
		case tone == "bad" || tone == "danger" || tone == "error":
			fillCol = colors.DangerSoft
			strokeCol = colors.Danger
			strokeW = 1.25
		}

		p.Fill(box, fillCol, 9)
		p.Stroke(box, strokeCol, 9, strokeW)

		// Clip text neatly inside the node box.
		inner := ui.Rect{X: box.X + 6, Y: box.Y + 2, W: max(4, box.W-12), H: max(4, box.H-4)}
		p.Clip(inner, 4, func() {
			if nl.detailTL != nil {
				totalTextH := nl.titleH + 2 + nl.detailH
				topY := box.Y + (box.H-totalTextH)/2
				tx := box.X + max(6, (box.W-nl.titleW)/2)
				dx := box.X + max(6, (box.W-nl.detailW)/2)
				p.TextLayout(nl.titleTL, tx, topY, colors.Text)
				p.TextLayout(nl.detailTL, dx, topY+nl.titleH+2, colors.Text3)
			} else {
				topY := box.Y + (box.H-nl.titleH)/2
				tx := box.X + max(6, (box.W-nl.titleW)/2)
				p.TextLayout(nl.titleTL, tx, topY, colors.Text)
			}
		})
	}
}

func drawArrowHead(p *ui.Painter, tipX, tipY, dirX, dirY float32, col ui.Color) {
	length := float32(math.Hypot(float64(dirX), float64(dirY)))
	if length == 0 {
		return
	}
	ux, uy := dirX/length, dirY/length
	px, py := -uy, ux
	const headLen = float32(6.5)
	const headHalfW = float32(3.4)
	bx, by := tipX-ux*headLen, tipY-uy*headLen
	var tri ui.Path
	tri.MoveTo(tipX, tipY).
		LineTo(bx+px*headHalfW, by+py*headHalfW).
		LineTo(bx-px*headHalfW, by-py*headHalfW).
		Close()
	p.FillPath(&tri, col)
}
