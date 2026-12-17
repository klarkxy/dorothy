package deepui

// setField stores a lowered property on its typed Node field. Lowered values
// are string, float64, bool, nil, []any, map[string]any, formula and *Node
// (a badge in a table cell).

func (n *Node) stringField(key string) *string {
	switch key {
	case "label":
		return &n.Label
	case "unit":
		return &n.Unit
	case "deltaLabel":
		return &n.DeltaLabel
	case "deltaTone":
		return &n.DeltaTone
	case "variant":
		return &n.Variant
	case "kind":
		return &n.Kind
	case "xKey":
		return &n.XKey
	case "yKey":
		return &n.YKey
	case "colorKey":
		return &n.ColorKey
	case "select":
		return &n.Select
	case "src":
		return &n.Src
	case "alt":
		return &n.Alt
	case "direction":
		return &n.Direction
	case "customPlaceholder":
		return &n.CustomPlaceholder
	case "placeholder":
		return &n.PlaceholderText
	}
	return nil
}

func (n *Node) boolField(key string) *bool {
	switch key {
	case "sortable":
		return &n.Sortable
	case "freezeFirstColumn":
		return &n.FreezeFirstColumn
	case "stacked":
		return &n.Stacked
	case "collapsible":
		return &n.Collapsible
	case "numbered":
		return &n.Numbered
	case "multi":
		return &n.Multi
	case "allowCustom":
		return &n.AllowCustom
	case "multiline":
		return &n.Multiline
	case "readOnly":
		return &n.ReadOnly
	}
	return nil
}

func (n *Node) propField(key string) *Prop {
	switch key {
	case "text":
		return &n.Text
	case "value":
		return &n.Value
	case "tone":
		return &n.Tone
	case "caption":
		return &n.Caption
	case "delta":
		return &n.Delta
	case "target":
		return &n.Target
	case "percent":
		return &n.Percent
	case "max":
		return &n.Max
	case "min":
		return &n.Min
	case "step":
		return &n.Step
	case "valueLabel":
		return &n.ValueLabel
	}
	return nil
}

func (l *lowerer) setField(n *Node, key string, v any, line int) {
	bad := func(what string) { l.problem(line, "%s: expected %s", key, what) }
	if key == "let" {
		return // collected into Doc.Lets
	}
	if key == "id" {
		n.ID, _ = v.(string)
		return
	}
	if n.Type == TypeMath || n.Type == TypeMap {
		if n.Raw == nil {
			n.Raw = map[string]any{}
		}
		n.Raw[key] = rawValue(v)
		return
	}
	if p := n.stringField(key); p != nil {
		if s, ok := v.(string); ok {
			*p = s
		} else {
			bad("text")
		}
		return
	}
	if p := n.boolField(key); p != nil {
		if b, ok := v.(bool); ok {
			*p = b
		} else {
			bad("true or false")
		}
		return
	}
	if p := n.propField(key); p != nil {
		if prop, ok := asProp(v); ok {
			*p = prop
		} else {
			bad("a value or a formula")
		}
		return
	}
	if key == "children" {
		n.Children = v.([]*Node)
		return
	}
	if key == "maxLength" {
		if f, ok := v.(float64); ok {
			n.MaxLength = int(f)
		} else {
			bad("a number")
		}
		return
	}
	list, ok := v.([]any)
	if !ok {
		if rows, isRows := v.([][]any); isRows && key == "rows" {
			n.Rows = make([][]Cell, len(rows))
			for i, row := range rows {
				n.Rows[i] = make([]Cell, 0, len(row))
				for _, c := range row {
					if badge, isBadge := c.(*Node); isBadge {
						n.Rows[i] = append(n.Rows[i], Cell{Badge: badge})
					} else if prop, ok := asProp(c); ok {
						n.Rows[i] = append(n.Rows[i], Cell{Value: prop})
					}
				}
			}
			return
		}
		bad("a list")
		return
	}
	for _, el := range list {
		m, _ := el.(map[string]any)
		switch key {
		case "categories":
			if val, ok := asValue(el); ok {
				n.Categories = append(n.Categories, val)
			}
		case "trend":
			if f, ok := el.(float64); ok {
				n.Trend = append(n.Trend, f)
			}
		case "highlightRows":
			if f, ok := el.(float64); ok {
				n.HighlightRows = append(n.HighlightRows, int(f))
			}
		case "columns":
			n.Columns = append(n.Columns, Column{str(m, "key"), str(m, "label"), str(m, "format"), str(m, "currency")})
		case "series":
			s := Series{Name: str(m, "name"), Type: str(m, "type")}
			values, _ := m["values"].([]any)
			for _, x := range values {
				if p, ok := asProp(x); ok {
					s.Values = append(s.Values, p)
				}
			}
			n.Series = append(n.Series, s)
		case "segments":
			n.Segments = append(n.Segments, Segment{str(m, "label"), prop(m, "value"), str(m, "tone")})
		case "annotations":
			n.Annotations = append(n.Annotations, Annotation{str(m, "label"), num(m, "value"), str(m, "category")})
		case "data":
			row := map[string]Value{}
			for k, x := range m {
				if val, ok := asValue(x); ok {
					row[k] = val
				}
			}
			n.Data = append(n.Data, row)
		case "items":
			if n.Type == TypeSources {
				n.SourceItems = append(n.SourceItems, SourceItem{str(m, "label"), str(m, "url")})
			} else {
				n.StepItems = append(n.StepItems, StepItem{str(m, "label"), prop(m, "status"), prop(m, "detail"), prop(m, "time")})
			}
		case "nodes":
			emphasis, _ := m["emphasis"].(bool)
			n.Nodes = append(n.Nodes, FlowNode{
				ID: str(m, "id"), Label: str(m, "label"), Detail: str(m, "detail"), Tone: str(m, "tone"),
				Group: str(m, "group"), X: num(m, "x"), Y: num(m, "y"), Emphasis: emphasis,
			})
		case "edges":
			n.Edges = append(n.Edges, FlowEdge{
				ID: str(m, "id"), Source: str(m, "source"), Target: str(m, "target"), Label: str(m, "label"),
				Tone: str(m, "tone"), Style: str(m, "style"), Flow: str(m, "flow"), Width: num(m, "width"),
			})
		case "groups":
			g := FlowGroup{ID: str(m, "id"), Label: str(m, "label"), X: num(m, "x"), Y: num(m, "y"), Width: num(m, "width"), Height: num(m, "height")}
			members, _ := m["nodes"].([]any)
			for _, x := range members {
				if s, ok := x.(string); ok {
					g.Nodes = append(g.Nodes, s)
				}
			}
			n.Groups = append(n.Groups, g)
		case "options":
			if s, ok := el.(string); ok {
				n.Options = append(n.Options, Option{Label: s})
				continue
			}
			val, _ := asValue(m["value"])
			n.Options = append(n.Options, Option{Label: str(m, "label"), Value: val, Description: str(m, "description")})
		default:
			bad("no list")
			return
		}
	}
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func num(m map[string]any, key string) *float64 {
	if f, ok := m[key].(float64); ok {
		return &f
	}
	return nil
}

func prop(m map[string]any, key string) Prop {
	p, _ := asProp(m[key])
	return p
}

func asProp(v any) (Prop, bool) {
	if f, ok := v.(formula); ok {
		return Prop{Formula: string(f)}, true
	}
	val, ok := asValue(v)
	return Prop{Lit: val}, ok
}

func asValue(v any) (Value, bool) {
	switch x := v.(type) {
	case nil:
		return Value{}, true
	case string:
		return StringValue(x), true
	case float64:
		return NumberValue(x), true
	case bool:
		return BoolValue(x), true
	case []any:
		list := Value{Kind: ValList, List: []Value{}}
		for _, el := range x {
			val, ok := asValue(el)
			if !ok {
				return Value{}, false
			}
			list.List = append(list.List, val)
		}
		return list, true
	}
	return Value{}, false
}

// rawValue keeps a math or map prop in wire form: a formula becomes {"=": source}.
func rawValue(v any) any {
	switch x := v.(type) {
	case formula:
		return map[string]any{"=": string(x)}
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = rawValue(el)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, el := range x {
			out[k] = rawValue(el)
		}
		return out
	}
	return v
}
