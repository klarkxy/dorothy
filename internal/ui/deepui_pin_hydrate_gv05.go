package ui

import (
	"encoding/json"
	"fmt"
	"strings"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// FormatPinnedViewSubtitle builds the host-drawn header badge clearly showing
// read-only dormant status ("已固定 · 休眠"), refresh capability, trust level,
// snapshot freshness timestamp, and presentation revision.
func FormatPinnedViewSubtitle(reopened model.ReopenedPinnedViewResult) string {
	tsLabel := "未记录时间"
	if !reopened.ObservedAt.IsZero() {
		tsLabel = reopened.ObservedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Sprintf(
		"%s · %s · %s · 快照时间 %s · v%d",
		reopened.StatusLabel,
		reopened.CapabilityLabel,
		humanizeDeepViewTrust(reopened.Resolved.Snapshot.TrustLevel),
		tsLabel,
		reopened.Entry.PresentationRev,
	)
}

// FormatPinnedViewFallbackSummary produces the offline/no-WebView read-only
// fallback summary preserving dormancy, freshness, and snapshot identity.
func FormatPinnedViewFallbackSummary(reopened model.ReopenedPinnedViewResult, proj DeepViewComputedProjection) string {
	var b strings.Builder
	b.WriteString(FormatPinnedViewSubtitle(reopened))
	b.WriteString("\n")
	b.WriteString(fmt.Sprintf("固定入口：%s · 视图：%s · 快照：%s（零后台占用，重开不执行查询）\n",
		reopened.Entry.PinID, reopened.Entry.DefinitionID, reopened.Entry.SnapshotID))
	if cli := FormatDeepViewCLIFallback(proj); strings.TrimSpace(cli) != "" {
		b.WriteString(cli)
	} else if summary := strings.TrimSpace(reopened.Resolved.Presentation.RedactedSummary); summary != "" {
		b.WriteString(summary)
	}
	return strings.TrimSpace(b.String())
}

func hydrateCardStateFromReopenedPinLocked(store *deepViewStore, cardKey string, reopened model.ReopenedPinnedViewResult) *deepViewCardState {
	scope := DeepViewCardScope{
		WorkspaceID:   reopened.Entry.WorkspaceID,
		SegmentID:     reopened.Entry.SourceKey.SegmentID,
		MessageID:     reopened.Entry.SourceKey.MessageID,
		BlockID:       reopened.Entry.SourceKey.BlockID,
		SchemaVersion: reopened.Resolved.Presentation.SchemaVersion,
	}
	rawSrc := strings.TrimSpace(reopened.Resolved.Presentation.RawSource)
	var card *deepViewCardState
	if rawSrc != "" {
		card = store.cardStateWithScope(cardKey, rawSrc, scope)
	} else {
		card = newDeepViewCardState()
		card.cardKey = cardKey
		card.workspaceID = reopened.Entry.WorkspaceID
		card.segmentID = reopened.Entry.SourceKey.SegmentID
		card.doc = synthesizeDocFromLayout(reopened.Entry.Label, reopened.Resolved.Presentation.Layout)
		store.cards[cardKey] = card
		store.touchCard(card)
	}
	card.ensureMaps()
	srcCopy := reopened.Entry.SourceKey
	snapCopy := reopened.Resolved.Snapshot
	card.sourceKey = &srcCopy
	card.workspaceID = reopened.Entry.WorkspaceID
	card.segmentID = reopened.Entry.SourceKey.SegmentID
	card.generatedViewID = reopened.Entry.DefinitionID
	card.snapshotID = reopened.Entry.SnapshotID
	card.presentationRev = reopened.Entry.PresentationRev
	card.observedAt = reopened.ObservedAt
	card.resultSnapshot = &snapCopy
	card.streaming = false
	card.aborted = false
	card.degraded = false

	// Apply ONLY allowlisted non-sensitive display preferences; never restore
	// prior selections, drafts, or channel tokens.
	prefs := reopened.Entry.Preferences
	if card.doc != nil && card.doc.Root != nil {
		tableKey := firstTableKeyInDoc(card.doc.Root)
		if tableKey != "" {
			if prefs.FilterColumn != "" || prefs.FilterValue != "" {
				card.tableFilterCol[tableKey] = prefs.FilterColumn
				card.tableFilterVal[tableKey] = prefs.FilterValue
			}
			if prefs.SortColumn != "" {
				if colIdx := findTableColIndexInDoc(card.doc.Root, prefs.SortColumn); colIdx >= 0 {
					card.sortCol[tableKey] = colIdx
					card.sortAsc[tableKey] = prefs.SortAsc
				}
			}
		}
		if prefs.ActiveTab > 0 {
			tabKey := "tabs:0"
			v := prefs.ActiveTab
			card.tabSelected[tabKey] = &v
		}
	}
	card.localStateVersion++
	return card
}

func synthesizeDocFromLayout(fallbackTitle string, layout model.NormalizedViewLayout) *deepui.Doc {
	title := strings.TrimSpace(layout.Title)
	if title == "" {
		title = strings.TrimSpace(fallbackTitle)
	}
	if title == "" {
		title = "固定视图"
	}
	summary := strings.TrimSpace(layout.RedactedSummary)
	if summary == "" {
		summary = title
	}
	return &deepui.Doc{
		Title: title,
		Root: &deepui.Node{
			Type: deepui.TypeStack,
			Children: []*deepui.Node{
				{
					Type: deepui.TypeText,
					Text: deepui.Prop{Lit: deepui.StringValue(summary)},
				},
			},
		},
	}
}

func firstTableKeyInDoc(root *deepui.Node) string {
	idx := 0
	var walk func(n *deepui.Node) string
	walk = func(n *deepui.Node) string {
		if n == nil {
			return ""
		}
		if n.Type == deepui.TypeTable {
			return fmt.Sprintf("table:%d", idx)
		}
		for _, ch := range n.Children {
			if k := walk(ch); k != "" {
				return k
			}
		}
		return ""
	}
	return walk(root)
}

func findTableColIndexInDoc(root *deepui.Node, colKey string) int {
	var walk func(n *deepui.Node) int
	walk = func(n *deepui.Node) int {
		if n == nil {
			return -1
		}
		if n.Type == deepui.TypeTable {
			for i, col := range n.Columns {
				if strings.EqualFold(col.Key, colKey) || strings.EqualFold(col.Label, colKey) {
					return i
				}
			}
			return -1
		}
		for _, ch := range n.Children {
			if idx := walk(ch); idx >= 0 {
				return idx
			}
		}
		return -1
	}
	return walk(root)
}

func extractAllowlistedCardPreferencesLocked(card *deepViewCardState) model.PinnedViewPreferences {
	if card == nil {
		return model.PinnedViewPreferences{}
	}
	var prefs model.PinnedViewPreferences
	for tableKey, col := range card.tableFilterCol {
		if strings.TrimSpace(col) != "" {
			prefs.FilterColumn = strings.TrimSpace(col)
			prefs.FilterValue = strings.TrimSpace(card.tableFilterVal[tableKey])
			break
		}
	}
	if prefs.FilterValue == "" {
		for _, val := range card.tableFilterVal {
			if strings.TrimSpace(val) != "" {
				prefs.FilterValue = strings.TrimSpace(val)
				break
			}
		}
	}
	if card.doc != nil && card.doc.Root != nil {
		for tableKey, colIdx := range card.sortCol {
			if colIdx >= 0 {
				if key := tableColKeyByIndex(card.doc.Root, colIdx); key != "" {
					prefs.SortColumn = key
					prefs.SortAsc = card.sortAsc[tableKey]
					break
				}
			}
		}
	}
	for _, tabPtr := range card.tabSelected {
		if tabPtr != nil && *tabPtr > 0 {
			prefs.ActiveTab = *tabPtr
			break
		}
	}
	clean, err := model.SanitizePinnedViewPreferences(prefs)
	if err != nil {
		return model.PinnedViewPreferences{}
	}
	return clean
}

func tableColKeyByIndex(root *deepui.Node, idx int) string {
	var walk func(n *deepui.Node) string
	walk = func(n *deepui.Node) string {
		if n == nil {
			return ""
		}
		if n.Type == deepui.TypeTable && idx >= 0 && idx < len(n.Columns) {
			if k := strings.TrimSpace(n.Columns[idx].Key); k != "" {
				return k
			}
			return strings.TrimSpace(n.Columns[idx].Label)
		}
		for _, ch := range n.Children {
			if k := walk(ch); k != "" {
				return k
			}
		}
		return ""
	}
	return walk(root)
}

func decodePinActionData(data any, dst any) error {
	if data == nil {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode action data: %w", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode action data: %w", err)
	}
	return nil
}
