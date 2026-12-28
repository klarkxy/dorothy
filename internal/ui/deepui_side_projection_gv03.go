package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// IsDeepViewSideAppID reports whether appID belongs to an expanded DeepUI side App.
func IsDeepViewSideAppID(appID string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(appID)), DeepViewSideAppPrefix)
}

// DeepViewSideAppID constructs the deterministic SidebarManager AppID for a
// host-assigned GeneratedViewID (never derived from display title, D167/D169).
func DeepViewSideAppID(generatedViewID string) string {
	id := strings.TrimSpace(generatedViewID)
	if id == "" {
		id = "gv-card"
	}
	return DeepViewSideAppPrefix + id
}

func deriveGeneratedViewID(cardKey string, srcKey *model.GeneratedViewSourceKey) string {
	basis := strings.TrimSpace(cardKey)
	if srcKey != nil && srcKey.Validate() == nil {
		basis = srcKey.CanonicalKey()
	}
	if basis == "" {
		basis = "dv-card"
	}
	sum := sha256.Sum256([]byte("gv-def|" + basis))
	return "gv-" + hex.EncodeToString(sum[:8])
}

func deriveStaticSnapshotID(generatedViewID, src string) string {
	sum := sha256.Sum256([]byte("gv-snap|" + generatedViewID + "|" + src))
	return "snap-static-" + hex.EncodeToString(sum[:8])
}

// --- Shared Go-side table evaluation (identical for native UI and side WebView) ---

type deepComputedCell struct {
	val       deepui.Value
	text      string
	badge     *deepui.Node
	badgeTone string
	num       float64
	hasNum    bool
	unknown   bool
	spark     []float64
}

type deepTableEvalResult struct {
	resolved      [][]deepComputedCell
	colAllNum     []bool
	colHasVal     []bool
	colBarMax     []float64
	rowOrder      []int
	filterColKey  string
	filterColIdx  int
	filterVal     string
	sortCol       int
	sortAsc       bool
	hasSelRow     bool
	selRowIdx     int
	effectiveRows []DeepViewComputedRow
}

// computeDeepTableView runs the single shared Go-side evaluation, formatting,
// unknown-value detection, filtering, sorting, and row identity calculation
// consumed by both native renderDeepTable and ComputeDeepViewProjection (GV-03-1).
func computeDeepTableView(st *deepViewCardState, node *deepui.Node, env deepui.Env, tableKey string) deepTableEvalResult {
	cols := node.Columns
	res := deepTableEvalResult{
		resolved:     make([][]deepComputedCell, len(node.Rows)),
		colAllNum:    make([]bool, len(cols)),
		colHasVal:    make([]bool, len(cols)),
		colBarMax:    make([]float64, len(cols)),
		filterColIdx: -1,
		sortCol:      -1,
	}
	for ci := range cols {
		res.colAllNum[ci] = true
	}

	for ri, row := range node.Rows {
		res.resolved[ri] = make([]deepComputedCell, len(cols))
		for ci := range cols {
			if ci >= len(row) {
				res.resolved[ri][ci] = deepComputedCell{unknown: true, text: "未知"}
				continue
			}
			cell := row[ci]
			if cell.Badge != nil {
				bt := resolveString(cell.Badge.Text, env)
				tone := resolveString(cell.Badge.Tone, env)
				res.resolved[ri][ci] = deepComputedCell{
					badge:     cell.Badge,
					badgeTone: tone,
					text:      bt,
					unknown:   strings.TrimSpace(bt) == "",
				}
				if res.resolved[ri][ci].unknown {
					res.resolved[ri][ci].text = "未知"
				}
				res.colAllNum[ci] = false
				continue
			}
			v, err := cell.Value.Resolve(env)
			rc := deepComputedCell{val: v}
			if err != nil || v.Kind == deepui.ValNull {
				rc.unknown = true
				rc.text = "未知"
				res.resolved[ri][ci] = rc
				continue
			}
			if v.Kind == deepui.ValNumber {
				if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
					rc.unknown = true
					rc.text = "未知"
					res.resolved[ri][ci] = rc
					continue
				}
				rc.num = v.Num
				rc.hasNum = true
				res.colHasVal[ci] = true
				if math.Abs(v.Num) > res.colBarMax[ci] {
					res.colBarMax[ci] = math.Abs(v.Num)
				}
			} else if v.Kind == deepui.ValList {
				for _, el := range v.List {
					if el.Kind == deepui.ValNumber {
						rc.spark = append(rc.spark, el.Num)
					}
				}
				res.colAllNum[ci] = false
			} else if v.Kind == deepui.ValString {
				s := strings.TrimSpace(v.Str)
				if s != "" {
					res.colHasVal[ci] = true
					if !strings.HasPrefix(s, "¥") && !strings.HasPrefix(s, "$") && !strings.HasPrefix(s, "€") && !strings.HasPrefix(s, "£") {
						res.colAllNum[ci] = false
					}
				}
			}
			rc.text = formatTableCell(v, cols[ci])
			res.resolved[ri][ci] = rc
		}
	}

	if st != nil {
		res.filterColKey = strings.TrimSpace(st.tableFilterCol[tableKey])
		res.filterVal = strings.TrimSpace(st.tableFilterVal[tableKey])
	}
	if res.filterColKey != "" {
		for ci, col := range cols {
			if strings.EqualFold(col.Key, res.filterColKey) || strings.EqualFold(col.Label, res.filterColKey) {
				res.filterColIdx = ci
				break
			}
		}
	}

	matchesCell := func(rc deepComputedCell, needle string) bool {
		if needle == "" {
			return true
		}
		lowerNeedle := strings.ToLower(needle)
		if rc.unknown {
			return lowerNeedle == "unknown" || needle == "未知"
		}
		return strings.Contains(strings.ToLower(strings.TrimSpace(rc.text)), lowerNeedle)
	}

	res.rowOrder = make([]int, 0, len(node.Rows))
	for ri := range node.Rows {
		if res.filterVal != "" {
			if res.filterColIdx >= 0 {
				if !matchesCell(res.resolved[ri][res.filterColIdx], res.filterVal) {
					continue
				}
			} else {
				matched := false
				for ci := range cols {
					if matchesCell(res.resolved[ri][ci], res.filterVal) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
		}
		res.rowOrder = append(res.rowOrder, ri)
	}

	if st != nil {
		if sc, ok := st.sortCol[tableKey]; ok {
			res.sortCol = sc
		}
		res.sortAsc = st.sortAsc[tableKey]
	}
	if node.Sortable && res.sortCol >= 0 && res.sortCol < len(cols) {
		sort.SliceStable(res.rowOrder, func(a, b int) bool {
			ca := res.resolved[res.rowOrder[a]][res.sortCol]
			cb := res.resolved[res.rowOrder[b]][res.sortCol]
			if ca.unknown != cb.unknown {
				return !ca.unknown
			}
			if ca.unknown && cb.unknown {
				return false
			}
			var less bool
			if ca.hasNum && cb.hasNum {
				if ca.num == cb.num {
					return false
				}
				less = ca.num < cb.num
			} else {
				if ca.text == cb.text {
					return false
				}
				less = ca.text < cb.text
			}
			if res.sortAsc {
				return less
			}
			return !less
		})
	}

	if st != nil {
		if idx, ok := st.selectedRows[tableKey]; ok && idx >= 0 && idx < len(node.Rows) {
			res.selRowIdx = idx
			res.hasSelRow = true
		}
	}

	res.effectiveRows = make([]DeepViewComputedRow, 0, len(res.rowOrder))
	for _, origIdx := range res.rowOrder {
		cells := make([]DeepViewComputedCell, len(cols))
		for ci := range cols {
			rc := res.resolved[origIdx][ci]
			cells[ci] = DeepViewComputedCell{
				ColumnKey: tableColKey(cols[ci], ci),
				Display:   rc.text,
				Unknown:   rc.unknown,
				HasNumber: rc.hasNum,
				Number:    rc.num,
				BadgeText: func() string {
					if rc.badge != nil {
						return rc.text
					}
					return ""
				}(),
				BadgeTone: rc.badgeTone,
			}
		}
		rowID, objRef := resolveTableRowIdentity(st, origIdx, cols, res.resolved[origIdx])
		res.effectiveRows = append(res.effectiveRows, DeepViewComputedRow{
			RowIndex:  origIdx,
			RowID:     rowID,
			Selected:  res.hasSelRow && res.selRowIdx == origIdx,
			ObjectRef: objRef,
			Cells:     cells,
		})
	}
	return res
}

func tableColKey(col deepui.Column, idx int) string {
	if k := strings.TrimSpace(col.Key); k != "" {
		return k
	}
	return fmt.Sprintf("c%d", idx)
}

func resolveTableRowIdentity(st *deepViewCardState, rowOrigIdx int, cols []deepui.Column, cells []deepComputedCell) (string, *model.GeneratedViewObjectRef) {
	var objRef *model.GeneratedViewObjectRef
	if st != nil {
		if st.rowObjectRefs != nil {
			if ref, ok := st.rowObjectRefs[rowOrigIdx]; ok {
				cp := ref
				objRef = &cp
			}
		} else if st.resultSnapshot != nil && rowOrigIdx >= 0 && rowOrigIdx < len(st.resultSnapshot.Objects) {
			cp := st.resultSnapshot.Objects[rowOrigIdx]
			objRef = &cp
		}
	}
	if objRef != nil && strings.TrimSpace(objRef.ObjectID) != "" {
		return strings.TrimSpace(objRef.ObjectID), objRef
	}
	if len(cols) > 0 && len(cells) > 0 && !cells[0].unknown && strings.TrimSpace(cells[0].text) != "" {
		return strings.TrimSpace(cells[0].text), objRef
	}
	return fmt.Sprintf("row-%d", rowOrigIdx), objRef
}

func buildRowRefFromComputed(st *deepViewCardState, tableKey string, cols []deepui.Column, rowOrigIdx int, cells []deepComputedCell) DeepViewRowRef {
	cellsMap := make(map[string]string, len(cols))
	parts := make([]string, 0, len(cols))
	for ci, col := range cols {
		key := tableColKey(col, ci)
		lbl := strings.TrimSpace(col.Label)
		if lbl == "" {
			lbl = key
		}
		txt := "未知"
		if ci < len(cells) {
			txt = cells[ci].text
		}
		cellsMap[key] = txt
		parts = append(parts, fmt.Sprintf("%s=%s", lbl, txt))
	}
	rowID, _ := resolveTableRowIdentity(st, rowOrigIdx, cols, cells)
	var srcCopy *model.GeneratedViewSourceKey
	if st != nil && st.sourceKey != nil {
		cp := *st.sourceKey
		srcCopy = &cp
	}
	cardKey := ""
	if st != nil {
		cardKey = st.cardKey
	}
	return DeepViewRowRef{
		CardKey:   cardKey,
		SourceKey: srcCopy,
		TableID:   tableKey,
		RowIndex:  rowOrigIdx,
		RowID:     rowID,
		Summary:   strings.Join(parts, " · "),
		Cells:     cellsMap,
	}
}

// --- Shared Go-side Computed Projection (consumed by WebView + tests + CLI) ---

// DeepViewComputedCell is one evaluated, wire-safe table cell emitted by Go.
type DeepViewComputedCell struct {
	ColumnKey string  `json:"column_key"`
	Display   string  `json:"display"`
	Unknown   bool    `json:"unknown,omitempty"`
	HasNumber bool    `json:"has_number,omitempty"`
	Number    float64 `json:"number,omitempty"`
	BadgeText string  `json:"badge_text,omitempty"`
	BadgeTone string  `json:"badge_tone,omitempty"`
}

// DeepViewComputedRow is one filtered, sorted, selectable table row emitted by Go.
type DeepViewComputedRow struct {
	RowIndex  int                           `json:"row_index"`
	RowID     string                        `json:"row_id"`
	Selected  bool                          `json:"selected,omitempty"`
	ObjectRef *model.GeneratedViewObjectRef `json:"object_ref,omitempty"`
	Cells     []DeepViewComputedCell        `json:"cells"`
}

// DeepViewComputedTable captures the exact Go-evaluated state of one DeepUI table.
type DeepViewComputedTable struct {
	TableKey        string                       `json:"table_key"`
	NodeID          string                       `json:"node_id"`
	Caption         string                       `json:"caption,omitempty"`
	Sortable        bool                         `json:"sortable"`
	Columns         []model.ProjectedTableColumn `json:"columns"`
	TotalRows       int                          `json:"total_rows"`
	VisibleRows     []DeepViewComputedRow        `json:"visible_rows"`
	FilterColumnKey string                       `json:"filter_column_key,omitempty"`
	FilterValue     string                       `json:"filter_value,omitempty"`
	SortColumnIndex int                          `json:"sort_column_index"`
	SortAsc         bool                         `json:"sort_asc"`
	SelectedRowIdx  int                          `json:"selected_row_index"`
	SelectedRowID   string                       `json:"selected_row_id,omitempty"`
}

// DeepViewComputedProjection is the single sanitized Go-side calculation result
// rendered identically by the native card, expanded side WebView, and CLI fallback.
type DeepViewComputedProjection struct {
	CardKey           string                             `json:"card_key"`
	GeneratedViewID   string                             `json:"generated_view_id"`
	SnapshotID        string                             `json:"snapshot_id"`
	PresentationRev   int64                              `json:"presentation_rev"`
	SourceKey         *model.GeneratedViewSourceKey      `json:"source_key,omitempty"`
	TrustLevel        model.GeneratedViewTrustLevel      `json:"trust_level"`
	SnapshotStatus    model.SnapshotStatus               `json:"snapshot_status"`
	ObservedAt        time.Time                          `json:"observed_at"`
	ObservedAtLabel   string                             `json:"observed_at_label"`
	Coverage          model.SnapshotCoverage             `json:"coverage"`
	Refreshable       bool                               `json:"refreshable"`
	Title             string                             `json:"title"`
	RedactedSummary   string                             `json:"redacted_summary"`
	Degraded          bool                               `json:"degraded,omitempty"`
	DegradeReasons    []string                           `json:"degrade_reasons,omitempty"`
	Layout            model.NormalizedViewLayout         `json:"layout"`
	Values            map[string]model.ProjectedValue    `json:"values,omitempty"`
	Controls          map[string]model.ControlDescriptor `json:"controls,omitempty"`
	Tables            map[string]DeepViewComputedTable   `json:"tables,omitempty"`
	TableOrder        []string                           `json:"table_order,omitempty"`
	TabSelected       map[string]int                     `json:"tab_selected,omitempty"`
	StepsExpanded     map[string]bool                    `json:"steps_expanded,omitempty"`
	SelectedRows      map[string]DeepViewRowRef          `json:"selected_rows,omitempty"`
	Metrics           map[string]string                  `json:"metrics,omitempty"`
	Theme             string                             `json:"theme"`
	Dark              bool                               `json:"dark"`
	FontSize          int                                `json:"font_size"`
	FontFamily        string                             `json:"font_family"`
	LocalStateVersion uint64                             `json:"local_state_version"`
}

// ComputeDeepViewProjection evaluates a deepViewCardState into a sanitized,
// wire-safe DeepViewComputedProjection without running any Core query or model.
func ComputeDeepViewProjection(st *deepViewCardState, dark bool, fontSize int, fontFamily string) DeepViewComputedProjection {
	if fontSize <= 0 {
		fontSize = model.DefaultFontSize
	}
	fontSize = model.ClampFontSize(fontSize)
	themeName := "light"
	if dark {
		themeName = "dark"
	}
	if st == nil {
		return DeepViewComputedProjection{
			TrustLevel:     model.ViewTrustDegraded,
			SnapshotStatus: model.SnapshotStatusDegraded,
			Degraded:       true,
			DegradeReasons: []string{"card_not_found"},
			Theme:          themeName,
			Dark:           dark,
			FontSize:       fontSize,
			FontFamily:     fontFamily,
		}
	}
	st.ensureMaps()
	gvID := st.effectiveGeneratedViewID()
	snapID := st.effectiveSnapshotID()
	presRev := st.effectivePresentationRev()
	obsAt := st.effectiveObservedAt()

	trust := model.ViewTrustModelStatic
	snapStatus := model.SnapshotStatusStatic
	cov := model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: st.workspaceID}
	refreshable := false
	if st.resultSnapshot != nil {
		trust = st.resultSnapshot.TrustLevel
		snapStatus = st.resultSnapshot.Status
		cov = st.resultSnapshot.Coverage
		refreshable = st.resultSnapshot.IsRefreshable()
	}

	rowRefs := st.rowObjectRefs
	if len(rowRefs) == 0 && st.resultSnapshot != nil && len(st.resultSnapshot.Objects) > 0 {
		rowRefs = make(map[int]model.GeneratedViewObjectRef, len(st.resultSnapshot.Objects))
		for i, ref := range st.resultSnapshot.Objects {
			rowRefs[i] = ref
		}
	}

	layout := deepui.ProjectDoc(st.doc, st.src, deepui.ProjectOptions{
		SchemaVersion: st.schemaVersion,
		EnvOverride:   st.values,
		AllowPartial:  false,
		RowObjectRefs: rowRefs,
		FieldMappings: st.fieldMappings,
	})
	if st.degraded {
		layout.Degraded = true
		if st.degradeReason != "" {
			layout.DegradeReasons = append(layout.DegradeReasons, st.degradeReason)
		}
		trust = model.ViewTrustDegraded
		snapStatus = model.SnapshotStatusDegraded
	}

	title := strings.TrimSpace(layout.Title)
	if title == "" && st.doc != nil {
		title = strings.TrimSpace(st.doc.Title)
	}
	if title == "" {
		title = "卡片详情"
	}

	summary := strings.TrimSpace(layout.RedactedSummary)
	if summary == "" {
		summary = deepui.RedactSummary(st.src, 600)
	}

	valuesOut := make(map[string]model.ProjectedValue, len(st.values))
	for k, v := range st.values {
		valuesOut[k] = deepUIValueToProjected(v)
	}
	controlsOut := make(map[string]model.ControlDescriptor, len(layout.Controls))
	for _, ctrl := range layout.Controls {
		id := ctrl.EffectiveID()
		if id != "" {
			controlsOut[id] = ctrl
		}
	}

	tablesOut := map[string]DeepViewComputedTable{}
	var tableOrder []string
	metricsOut := map[string]string{}
	tabSelected := make(map[string]int, len(st.tabSelected))
	for k, ptr := range st.tabSelected {
		if ptr != nil {
			tabSelected[k] = *ptr
		}
	}
	stepsExpanded := make(map[string]bool, len(st.stepsExpanded))
	for k, v := range st.stepsExpanded {
		stepsExpanded[k] = v
	}
	selectedRows := make(map[string]DeepViewRowRef, len(st.selectedRowRefs))
	for k, v := range st.selectedRowRefs {
		selectedRows[k] = v
	}

	if st.doc != nil && st.doc.Root != nil && !layout.Degraded {
		env := deepui.Env{Values: st.values, Lets: st.doc.Lets}
		var walk func(n *deepui.Node, relPath string)
		walk = func(n *deepui.Node, relPath string) {
			if n == nil {
				return
			}
			switch n.Type {
			case deepui.TypeMetric:
				val, err := n.Value.Resolve(env)
				txt := "未知"
				if err == nil && val.Kind != deepui.ValNull {
					if val.Kind != deepui.ValNumber || (!math.IsNaN(val.Num) && !math.IsInf(val.Num, 0)) {
						txt = formatDisplayValue(val)
					}
				}
				if n.Unit != "" && txt != "未知" {
					txt += " " + n.Unit
				}
				key := strings.TrimSpace(n.ID)
				if key == "" && st.doc.DeclaredNames != nil {
					key = strings.TrimSpace(st.doc.DeclaredNames[n])
				}
				if key == "" {
					key = n.Label
				}
				if key != "" {
					metricsOut[key] = txt
				}
			case deepui.TypeTable:
				tKey := stableNodeStateKey(st.doc, n, relPath)
				eval := computeDeepTableView(st, n, env, tKey)
				projCols := make([]model.ProjectedTableColumn, len(n.Columns))
				for ci, col := range n.Columns {
					projCols[ci] = model.ProjectedTableColumn{
						Key:        tableColKey(col, ci),
						Label:      col.Label,
						Format:     col.Format,
						Currency:   col.Currency,
						Filterable: true,
						Sortable:   n.Sortable,
					}
				}
				caption := ""
				if n.Caption.IsSet() {
					caption = resolveString(n.Caption, env)
				}
				selIdx := -1
				selID := ""
				if eval.hasSelRow {
					selIdx = eval.selRowIdx
					selID, _ = resolveTableRowIdentity(st, eval.selRowIdx, n.Columns, eval.resolved[eval.selRowIdx])
				}
				nodeID := strings.TrimSpace(n.ID)
				if nodeID == "" && st.doc.DeclaredNames != nil {
					nodeID = strings.TrimSpace(st.doc.DeclaredNames[n])
				}
				if nodeID == "" {
					nodeID = tKey
				}
				tablesOut[tKey] = DeepViewComputedTable{
					TableKey:        tKey,
					NodeID:          nodeID,
					Caption:         caption,
					Sortable:        n.Sortable,
					Columns:         projCols,
					TotalRows:       len(n.Rows),
					VisibleRows:     eval.effectiveRows,
					FilterColumnKey: eval.filterColKey,
					FilterValue:     eval.filterVal,
					SortColumnIndex: eval.sortCol,
					SortAsc:         eval.sortAsc,
					SelectedRowIdx:  selIdx,
					SelectedRowID:   selID,
				}
				tableOrder = append(tableOrder, tKey)
			case deepui.TypeStack:
				for i, ch := range n.Children {
					walk(ch, fmt.Sprintf("%s/s%d", relPath, i))
				}
			case deepui.TypeRow:
				for i, ch := range n.Children {
					walk(ch, fmt.Sprintf("%s/r%d", relPath, i))
				}
			case deepui.TypeTabs:
				for i, ch := range n.Children {
					walk(ch, fmt.Sprintf("%s/t%d", relPath, i))
				}
			}
		}
		walk(st.doc.Root, "root")
	}

	var srcCopy *model.GeneratedViewSourceKey
	if st.sourceKey != nil {
		cp := *st.sourceKey
		srcCopy = &cp
	}

	obsLabel := "—"
	if !obsAt.IsZero() {
		obsLabel = obsAt.UTC().Format("2006-01-02 15:04 UTC")
	}

	return DeepViewComputedProjection{
		CardKey:           st.cardKey,
		GeneratedViewID:   gvID,
		SnapshotID:        snapID,
		PresentationRev:   presRev,
		SourceKey:         srcCopy,
		TrustLevel:        trust,
		SnapshotStatus:    snapStatus,
		ObservedAt:        obsAt,
		ObservedAtLabel:   obsLabel,
		Coverage:          cov,
		Refreshable:       refreshable,
		Title:             title,
		RedactedSummary:   summary,
		Degraded:          layout.Degraded,
		DegradeReasons:    layout.DegradeReasons,
		Layout:            layout,
		Values:            valuesOut,
		Controls:          controlsOut,
		Tables:            tablesOut,
		TableOrder:        tableOrder,
		TabSelected:       tabSelected,
		StepsExpanded:     stepsExpanded,
		SelectedRows:      selectedRows,
		Metrics:           metricsOut,
		Theme:             themeName,
		Dark:              dark,
		FontSize:          fontSize,
		FontFamily:        fontFamily,
		LocalStateVersion: st.localStateVersion,
	}
}

func deepUIValueToProjected(v deepui.Value) model.ProjectedValue {
	switch v.Kind {
	case deepui.ValNumber:
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return model.ProjectedNull()
		}
		return model.ProjectedNumber(v.Num, formatGroupedFloat(v.Num))
	case deepui.ValString:
		return model.ProjectedString(v.Str)
	case deepui.ValBool:
		return model.ProjectedBool(v.Bool)
	case deepui.ValList:
		items := make([]model.ProjectedValue, len(v.List))
		for i, el := range v.List {
			items[i] = deepUIValueToProjected(el)
		}
		return model.ProjectedList(items...)
	default:
		return model.ProjectedNull()
	}
}

func projectedValueToDeepUI(pv model.ProjectedValue) (deepui.Value, bool) {
	switch pv.Kind {
	case model.ProjectedValNumber:
		if pv.Num == nil || math.IsNaN(*pv.Num) || math.IsInf(*pv.Num, 0) {
			return deepui.Value{}, false
		}
		return deepui.NumberValue(*pv.Num), true
	case model.ProjectedValString:
		return deepui.StringValue(pv.Str), true
	case model.ProjectedValBool:
		if pv.Bool == nil {
			return deepui.Value{}, false
		}
		return deepui.BoolValue(*pv.Bool), true
	case model.ProjectedValList:
		items := make([]deepui.Value, 0, len(pv.List))
		for _, el := range pv.List {
			dv, ok := projectedValueToDeepUI(el)
			if !ok {
				return deepui.Value{}, false
			}
			items = append(items, dv)
		}
		return deepui.ListValue(items...), true
	case model.ProjectedValNull:
		return deepui.Value{}, true
	default:
		return deepui.Value{}, false
	}
}

// FormatDeepViewCLIFallback formats a DeepViewComputedProjection as plain text
// for CLI / headless / degraded WebView fallback, preserving exact Go-computed
// numbers, row order, unknown markers, data timestamp, and selection (D166, GV-03).
func FormatDeepViewCLIFallback(proj DeepViewComputedProjection) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s · %s · v%d]\n", proj.Title, proj.GeneratedViewID, proj.SnapshotID, proj.PresentationRev)
	fmt.Fprintf(&b, "来源：%s · 数据时间：%s\n", humanizeDeepViewTrust(proj.TrustLevel), proj.ObservedAtLabel)
	if proj.Degraded {
		fmt.Fprintf(&b, "状态：已降级只读 (%s)\n", strings.Join(proj.DegradeReasons, "; "))
		if proj.RedactedSummary != "" {
			fmt.Fprintf(&b, "摘要：%s\n", proj.RedactedSummary)
		}
		return strings.TrimSpace(b.String())
	}
	if len(proj.Metrics) > 0 {
		keys := make([]string, 0, len(proj.Metrics))
		for k := range proj.Metrics {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, proj.Metrics[k]))
		}
		fmt.Fprintf(&b, "指标：%s\n", strings.Join(parts, " · "))
	}
	for _, tKey := range proj.TableOrder {
		tbl := proj.Tables[tKey]
		fmt.Fprintf(&b, "表格 %s（显示 %d/%d 行", tbl.NodeID, len(tbl.VisibleRows), tbl.TotalRows)
		if tbl.FilterValue != "" {
			fmt.Fprintf(&b, "，筛选=%s", tbl.FilterValue)
		}
		if tbl.SelectedRowID != "" {
			fmt.Fprintf(&b, "，已选=%s", tbl.SelectedRowID)
		}
		b.WriteString("）：\n")
		for _, row := range tbl.VisibleRows {
			mark := " "
			if row.Selected {
				mark = "*"
			}
			vals := make([]string, len(row.Cells))
			for i, cell := range row.Cells {
				vals[i] = cell.Display
			}
			fmt.Fprintf(&b, "  %s [%s] %s\n", mark, row.RowID, strings.Join(vals, " | "))
		}
	}
	return strings.TrimSpace(b.String())
}

func humanizeDeepViewTrust(trust model.GeneratedViewTrustLevel) string {
	switch trust {
	case model.ViewTrustHostVerified:
		return "已核验快照"
	case model.ViewTrustDegraded:
		return "降级只读"
	default:
		return "静态视图"
	}
}

// --- Live Inline Card <-> Side Panel Expansion Verification ---

// DeepViewExpansionStatus describes whether a specific DeepUI card is currently
// open as the active side panel, verified strictly against live
// SidebarSnapshot.ActivePanel + GeneratedViewID + SnapshotID.
type DeepViewExpansionStatus struct {
	Expanded        bool
	StatusLabel     string
	LocateLabel     string
	ActiveAppID     string
	ActiveViewID    string
	GeneratedViewID string
	SnapshotID      string
	PresentationRev int64
}

// IsCardExpandedInSidePanel returns true only when active is a live open DeepUI
// side panel matching the card's exact GeneratedViewID and SnapshotID.
func IsCardExpandedInSidePanel(st *deepViewCardState, active *SideAppSnapshot) bool {
	if st == nil || active == nil {
		return false
	}
	if active.Status == ViewStatusClosed || !IsDeepViewSideAppID(active.AppID) {
		return false
	}
	gvID := st.effectiveGeneratedViewID()
	snapID := st.effectiveSnapshotID()
	return gvID != "" && snapID != "" &&
		active.GeneratedViewID == gvID &&
		active.SnapshotID == snapID
}

// BuildDeepViewExpansionStatus constructs the inline card badge and locate
// target label verified against live SidebarSnapshot.ActivePanel.
func BuildDeepViewExpansionStatus(st *deepViewCardState, active *SideAppSnapshot, wideLayout bool) DeepViewExpansionStatus {
	if st == nil {
		return DeepViewExpansionStatus{}
	}
	gvID := st.effectiveGeneratedViewID()
	snapID := st.effectiveSnapshotID()
	presRev := st.effectivePresentationRev()
	out := DeepViewExpansionStatus{
		GeneratedViewID: gvID,
		SnapshotID:      snapID,
		PresentationRev: presRev,
	}
	if !IsCardExpandedInSidePanel(st, active) {
		return out
	}
	out.Expanded = true
	out.ActiveAppID = active.AppID
	out.ActiveViewID = active.ViewID
	if wideLayout {
		out.StatusLabel = "已在右侧展开"
	} else {
		out.StatusLabel = "已在侧边展开"
	}
	title := strings.TrimSpace(active.Title)
	if title == "" {
		title = "侧边详情"
	}
	out.LocateLabel = "定位到 " + truncateRunes(title, 18)
	return out
}
