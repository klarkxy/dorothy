package ui

import (
	"fmt"
	"slices"
	"strings"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// --- Fail-closed message validation & application helpers ---

func applyValidatedControlMessage(card *deepViewCardState, controlID string, val *model.ProjectedValue) error {
	if controlID == "" || val == nil {
		return ErrDeepViewInvalidControl
	}
	info, exists := card.controls[controlID]
	if !exists {
		return fmt.Errorf("%w: %q", ErrDeepViewInvalidControl, controlID)
	}
	if err := validateSafeProjectedValue(*val); err != nil {
		return err
	}
	if err := info.Desc.ValidateValue(*val); err != nil {
		return fmt.Errorf("%w: %v", ErrDeepViewInvalidControl, err)
	}
	dv, ok := projectedValueToDeepUI(*val)
	if !ok {
		return fmt.Errorf("%w: invalid typed value", ErrDeepViewInvalidControl)
	}
	if valid, reason := validateEditedControlValue(info, dv); !valid {
		return fmt.Errorf("%w: %s", ErrDeepViewInvalidControl, reason)
	}
	card.recordUserEdit(controlID, dv)
	return nil
}

func validateSafeProjectedValue(pv model.ProjectedValue) error {
	switch pv.Kind {
	case model.ProjectedValString:
		if ok, reason := deepui.ValidateSafeText(pv.Str); !ok {
			return fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
	case model.ProjectedValList:
		for _, el := range pv.List {
			if err := validateSafeProjectedValue(el); err != nil {
				return err
			}
		}
	}
	return nil
}

func findCardTableByID(card *deepViewCardState, tableID string) (string, *deepui.Node, bool) {
	if card == nil || card.doc == nil || card.doc.Root == nil {
		return "", nil, false
	}
	want := strings.TrimSpace(tableID)
	var foundKey string
	var foundNode *deepui.Node
	var walk func(n *deepui.Node, relPath string)
	walk = func(n *deepui.Node, relPath string) {
		if n == nil || foundNode != nil {
			return
		}
		if n.Type == deepui.TypeTable {
			tKey := stableNodeStateKey(card.doc, n, relPath)
			nodeID := strings.TrimSpace(n.ID)
			if nodeID == "" && card.doc.DeclaredNames != nil {
				nodeID = strings.TrimSpace(card.doc.DeclaredNames[n])
			}
			if want != "" && (tKey == want || (nodeID != "" && nodeID == want)) {
				foundKey = tKey
				foundNode = n
				return
			}
		}
		switch n.Type {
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
	walk(card.doc.Root, "root")
	return foundKey, foundNode, foundNode != nil
}

func applyValidatedTableFilter(card *deepViewCardState, tableID, columnKey, query string) error {
	tKey, tbl, ok := findCardTableByID(card, tableID)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrDeepViewInvalidControl, tableID)
	}
	if len(query) > maxDeepViewFilterBytes {
		return ErrDeepViewMessageTooLarge
	}
	if okSafe, reason := deepui.ValidateSafeText(query); !okSafe {
		return fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
	}
	cleanCol := strings.TrimSpace(columnKey)
	if cleanCol != "" {
		if okSafe, reason := deepui.ValidateSafeText(cleanCol); !okSafe {
			return fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		colFound := false
		for ci, col := range tbl.Columns {
			ck := tableColKey(col, ci)
			if strings.EqualFold(ck, cleanCol) || strings.EqualFold(col.Label, cleanCol) {
				cleanCol = ck
				colFound = true
				break
			}
		}
		if !colFound {
			return fmt.Errorf("%w: column %q", ErrDeepViewOutOfBoundsField, columnKey)
		}
	}
	card.ensureMaps()
	card.tableFilterCol[tKey] = cleanCol
	card.tableFilterVal[tKey] = strings.TrimSpace(query)
	if ptr := card.tableFilterInput[tKey]; ptr != nil {
		*ptr = card.tableFilterVal[tKey]
	} else {
		v := card.tableFilterVal[tKey]
		card.tableFilterInput[tKey] = &v
	}
	if card.tableFilterVal[tKey] != "" {
		card.tableFilterOpen[tKey] = true
	}
	card.localStateVersion++
	return nil
}

func applyValidatedTableSort(card *deepViewCardState, tableID, columnKey string, colIdxPtr *int, ascPtr *bool) error {
	tKey, tbl, ok := findCardTableByID(card, tableID)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrDeepViewInvalidControl, tableID)
	}
	if !tbl.Sortable {
		return fmt.Errorf("%w: table %q is not sortable", ErrDeepViewActionForbidden, tableID)
	}
	colIdx := -1
	if strings.TrimSpace(columnKey) != "" {
		cleanCol := strings.TrimSpace(columnKey)
		if okSafe, reason := deepui.ValidateSafeText(cleanCol); !okSafe {
			return fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		for ci, col := range tbl.Columns {
			if strings.EqualFold(tableColKey(col, ci), cleanCol) || strings.EqualFold(col.Label, cleanCol) {
				colIdx = ci
				break
			}
		}
		if colIdx < 0 {
			return fmt.Errorf("%w: sort column %q", ErrDeepViewOutOfBoundsField, columnKey)
		}
	} else if colIdxPtr != nil {
		if *colIdxPtr < 0 || *colIdxPtr >= len(tbl.Columns) {
			return fmt.Errorf("%w: sort column index %d", ErrDeepViewOutOfBoundsField, *colIdxPtr)
		}
		colIdx = *colIdxPtr
	} else {
		return fmt.Errorf("%w: missing sort column", ErrDeepViewOutOfBoundsField)
	}
	card.ensureMaps()
	asc := true
	if ascPtr != nil {
		asc = *ascPtr
	} else if curCol, has := card.sortCol[tKey]; has && curCol == colIdx {
		asc = !card.sortAsc[tKey]
	}
	card.sortCol[tKey] = colIdx
	card.sortAsc[tKey] = asc
	card.localStateVersion++
	return nil
}

func collectCardGrantedObjects(card *deepViewCardState, generatedViewID string) map[string]bool {
	granted := make(map[string]bool)
	if strings.TrimSpace(generatedViewID) != "" {
		granted["view:"+strings.TrimSpace(generatedViewID)] = true
	}
	if card == nil {
		return granted
	}
	if card.resultSnapshot != nil {
		for _, obj := range card.resultSnapshot.Objects {
			if id := strings.TrimSpace(obj.ObjectID); id != "" {
				granted[id] = true
			}
		}
	}
	for _, ref := range card.rowObjectRefs {
		if id := strings.TrimSpace(ref.ObjectID); id != "" {
			granted[id] = true
		}
	}
	if card.doc != nil && card.doc.Root != nil {
		env := deepui.Env{Values: card.values, Lets: card.doc.Lets}
		var walk func(n *deepui.Node, relPath string)
		walk = func(n *deepui.Node, relPath string) {
			if n == nil {
				return
			}
			if n.Type == deepui.TypeTable {
				tKey := stableNodeStateKey(card.doc, n, relPath)
				// Compute unfiltered cells so every row in this card's table is granted
				// even if currently hidden by a client-local filter.
				eval := computeDeepTableView(card, n, env, tKey)
				for ri := range n.Rows {
					id, objRef := resolveTableRowIdentity(card, ri, n.Columns, eval.resolved[ri])
					if id != "" {
						granted[id] = true
					}
					if objRef != nil && strings.TrimSpace(objRef.ObjectID) != "" {
						granted[strings.TrimSpace(objRef.ObjectID)] = true
					}
				}
			}
			switch n.Type {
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
		walk(card.doc.Root, "root")
	}
	return granted
}

func applyValidatedRowSelect(card *deepViewCardState, tableID, rowID string, rowIdxPtr *int, clearSel bool, granted map[string]bool, enforceGrants bool) (*DeepViewRowRef, bool, error) {
	tKey, tbl, ok := findCardTableByID(card, tableID)
	if !ok {
		return nil, false, fmt.Errorf("%w: table %q", ErrDeepViewInvalidControl, tableID)
	}
	card.ensureMaps()
	if clearSel {
		delete(card.selectedRows, tKey)
		delete(card.selectedRowRefs, tKey)
		card.localStateVersion++
		return nil, true, nil
	}
	env := deepui.Env{Values: card.values, Lets: card.doc.Lets}
	eval := computeDeepTableView(card, tbl, env, tKey)

	targetIdx := -1
	cleanRowID := strings.TrimSpace(rowID)
	if cleanRowID != "" {
		if okSafe, reason := deepui.ValidateSafeText(cleanRowID); !okSafe {
			return nil, false, fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		for ri := range tbl.Rows {
			id, objRef := resolveTableRowIdentity(card, ri, tbl.Columns, eval.resolved[ri])
			if id == cleanRowID || (objRef != nil && objRef.ObjectID == cleanRowID) {
				targetIdx = ri
				break
			}
		}
		if targetIdx < 0 {
			return nil, false, fmt.Errorf("%w: row %q not in view scope", ErrViewObjectForbidden, cleanRowID)
		}
	} else if rowIdxPtr != nil {
		if *rowIdxPtr < 0 || *rowIdxPtr >= len(tbl.Rows) {
			return nil, false, fmt.Errorf("%w: row index %d out of range", ErrViewObjectForbidden, *rowIdxPtr)
		}
		targetIdx = *rowIdxPtr
	} else {
		return nil, false, fmt.Errorf("%w: missing row_id or row_index", ErrViewObjectForbidden)
	}

	resolvedID, objRef := resolveTableRowIdentity(card, targetIdx, tbl.Columns, eval.resolved[targetIdx])
	if enforceGrants {
		allowed := granted != nil && granted[resolvedID]
		if !allowed && granted != nil && objRef != nil && objRef.ObjectID != "" {
			allowed = granted[objRef.ObjectID]
		}
		if !allowed {
			return nil, false, fmt.Errorf("%w: object %q not granted", ErrViewObjectForbidden, resolvedID)
		}
	}

	ref := buildRowRefFromComputed(card, tKey, tbl.Columns, targetIdx, eval.resolved[targetIdx])
	card.selectedRows[tKey] = targetIdx
	card.selectedRowRefs[tKey] = ref
	card.localStateVersion++
	return &ref, false, nil
}

func applyValidatedTabSelect(card *deepViewCardState, tabsID string, tabIdxPtr *int) error {
	if tabIdxPtr == nil || card == nil || card.doc == nil || card.doc.Root == nil {
		return ErrDeepViewInvalidControl
	}
	want := strings.TrimSpace(tabsID)
	var foundKey string
	var foundNode *deepui.Node
	var walk func(n *deepui.Node, relPath string)
	walk = func(n *deepui.Node, relPath string) {
		if n == nil || foundNode != nil {
			return
		}
		if n.Type == deepui.TypeTabs {
			key := stableNodeStateKey(card.doc, n, relPath)
			nodeID := strings.TrimSpace(n.ID)
			if nodeID == "" && card.doc.DeclaredNames != nil {
				nodeID = strings.TrimSpace(card.doc.DeclaredNames[n])
			}
			if want != "" && (key == want || (nodeID != "" && nodeID == want)) {
				foundKey = key
				foundNode = n
				return
			}
		}
		switch n.Type {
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
	walk(card.doc.Root, "root")
	if foundNode == nil {
		return fmt.Errorf("%w: tabs %q", ErrDeepViewInvalidControl, tabsID)
	}
	idx := *tabIdxPtr
	if idx < 0 || idx >= len(foundNode.Children) {
		return fmt.Errorf("%w: tab index %d", ErrDeepViewOutOfBoundsField, idx)
	}
	card.ensureMaps()
	if ptr := card.tabSelected[foundKey]; ptr != nil {
		*ptr = idx
	} else {
		v := idx
		card.tabSelected[foundKey] = &v
	}
	card.localStateVersion++
	return nil
}

func applyValidatedStepsToggle(card *deepViewCardState, stepsID string, expandedPtr *bool) error {
	if card == nil || card.doc == nil || card.doc.Root == nil {
		return ErrDeepViewInvalidControl
	}
	want := strings.TrimSpace(stepsID)
	var foundKey string
	var foundNode *deepui.Node
	var walk func(n *deepui.Node, relPath string)
	walk = func(n *deepui.Node, relPath string) {
		if n == nil || foundNode != nil {
			return
		}
		if n.Type == deepui.TypeSteps {
			key := stableNodeStateKey(card.doc, n, relPath)
			nodeID := strings.TrimSpace(n.ID)
			if nodeID == "" && card.doc.DeclaredNames != nil {
				nodeID = strings.TrimSpace(card.doc.DeclaredNames[n])
			}
			if want != "" && (key == want || (nodeID != "" && nodeID == want)) {
				foundKey = key
				foundNode = n
				return
			}
		}
		switch n.Type {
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
	walk(card.doc.Root, "root")
	if foundNode == nil {
		return fmt.Errorf("%w: steps %q", ErrDeepViewInvalidControl, stepsID)
	}
	card.ensureMaps()
	next := !card.stepsExpanded[foundKey]
	if expandedPtr != nil {
		next = *expandedPtr
	}
	card.stepsExpanded[foundKey] = next
	card.localStateVersion++
	return nil
}

func buildValidatedDraftProposal(card *deepViewCardState, msg DeepViewSideMessage) (*DeepViewDraftProposal, error) {
	if card == nil || card.doc == nil || card.doc.Root == nil {
		return nil, ErrDeepViewNotFound
	}
	// Row quote from an already-selected validated table row.
	if strings.TrimSpace(msg.TableID) != "" {
		tKey, _, ok := findCardTableByID(card, msg.TableID)
		if !ok {
			return nil, fmt.Errorf("%w: table %q", ErrDeepViewInvalidControl, msg.TableID)
		}
		ref, has := card.selectedRowRefs[tKey]
		if !has {
			return nil, fmt.Errorf("%w: no selected row", ErrViewObjectForbidden)
		}
		quote := ref.FormatDraftQuote()
		if okSafe, reason := deepui.ValidateSafeText(quote); !okSafe {
			return nil, fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		return &DeepViewDraftProposal{
			Text:        quote,
			SourceLabel: "侧边表格行引用",
			CardKey:     card.cardKey,
			Kind:        "row_ref",
		}, nil
	}
	// Submit summary proposal from a real Submit control in the document.
	ctrlID := strings.TrimSpace(msg.ControlID)
	if ctrlID == "" {
		return nil, ErrDeepViewInvalidControl
	}
	var matchedSubmit *deepui.Node
	var matchedOptions *deepui.Node
	var walk func(n *deepui.Node)
	walk = func(n *deepui.Node) {
		if n == nil {
			return
		}
		id := strings.TrimSpace(n.ID)
		if id == "" && card.doc.DeclaredNames != nil {
			id = strings.TrimSpace(card.doc.DeclaredNames[n])
		}
		if id == ctrlID {
			if n.Type == deepui.TypeSubmit {
				matchedSubmit = n
			} else if n.Type == deepui.TypeOptions {
				matchedOptions = n
			}
		}
		for _, ch := range n.Children {
			walk(ch)
		}
	}
	walk(card.doc.Root)
	if matchedSubmit != nil {
		env := deepui.Env{Values: card.values, Lets: card.doc.Lets}
		summary := formatDeepViewSummary(card.doc, env)
		if summary == "" {
			summary = strings.TrimSpace(matchedSubmit.Label)
		}
		if okSafe, reason := deepui.ValidateSafeText(summary); !okSafe {
			return nil, fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		return &DeepViewDraftProposal{
			Text:        summary,
			SourceLabel: "侧边表单摘要",
			CardKey:     card.cardKey,
			Kind:        "submit",
		}, nil
	}
	if matchedOptions != nil && msg.Value != nil && msg.Value.Kind == model.ProjectedValString {
		chosen := strings.TrimSpace(msg.Value.Str)
		allowed := make([]string, 0, len(matchedOptions.Options))
		for _, opt := range matchedOptions.Options {
			allowed = append(allowed, strings.TrimSpace(opt.Label))
		}
		if !slices.Contains(allowed, chosen) {
			return nil, fmt.Errorf("%w: option %q not allowed", ErrDeepViewInvalidControl, chosen)
		}
		if okSafe, reason := deepui.ValidateSafeText(chosen); !okSafe {
			return nil, fmt.Errorf("%w: %s", ErrDeepViewUnsafePayload, reason)
		}
		return &DeepViewDraftProposal{
			Text:        chosen,
			SourceLabel: "侧边选项",
			CardKey:     card.cardKey,
			Kind:        "option",
		}, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrDeepViewInvalidControl, ctrlID)
}
