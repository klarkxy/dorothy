package ui

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// deepViewStore holds per-card reactive input state, active tabs, local table
// filter/sort/selection state, turn-migration guards, and parsed document
// caches across frames for every rendered Deep View card.
type deepViewStore struct {
	cards            map[string]*deepViewCardState
	images           map[string]*ui.Bitmap
	migratedTurns    map[string]bool
	migratedStreams  map[string]model.GeneratedViewStreamMigration
	abortedTurns     map[string]bool
	maxCards         int
	accessSeq        uint64
	nowFn            func() time.Time
	workspaceDir     string
	onCopy           func(string) // optional hook used by tests alongside c.WriteClipboard
	onOpenSideDetail func(cardKey, title, summary string)
}

type deepViewCardState struct {
	cardKey       string
	src           string
	doc           *deepui.Doc
	lastValidDoc  *deepui.Doc
	lastValidSrc  string
	controls      map[string]cardControlInfo
	values        map[string]deepui.Value
	edited        map[string]bool
	invalidated   map[string]InvalidatedControlInput
	dirty         bool
	workspaceID   string
	segmentID     string
	turnID        string
	blockIndex    int
	schemaVersion int
	sourceKey     *model.GeneratedViewSourceKey
	streamKey     *model.GeneratedViewStreamKey
	migratedFrom  *model.GeneratedViewStreamKey
	streaming     bool
	turnClosing   bool
	aborted       bool
	degraded      bool
	degradeReason string
	lastStreaming bool
	lastFenceOpen bool
	lastSchemaVer int
	lastAborted   bool
	lastAccessSeq uint64

	sliders          map[string]*float64
	toggles          map[string]*bool
	inputs           map[string]*string
	tabSelected      map[string]*int
	stepsExpanded    map[string]bool
	sortCol          map[string]int
	sortAsc          map[string]bool
	tableFilterCol   map[string]string
	tableFilterVal   map[string]string
	tableFilterInput map[string]*string
	tableFilterOpen  map[string]bool
	selectedRows     map[string]int
	selectedRowRefs  map[string]DeepViewRowRef
	copiedUntil      time.Time
}

func newDeepViewStore() *deepViewStore {
	return &deepViewStore{
		cards:           map[string]*deepViewCardState{},
		images:          map[string]*ui.Bitmap{},
		migratedTurns:   map[string]bool{},
		migratedStreams: map[string]model.GeneratedViewStreamMigration{},
		abortedTurns:    map[string]bool{},
		maxCards:        defaultMaxDeepViewCards,
		nowFn:           time.Now,
	}
}

func (s *deepViewStore) cardState(cardKey, src string) *deepViewCardState {
	return s.cardStateWithScope(cardKey, src, DeepViewCardScope{})
}

// setValue updates a bound input value for cardKey so reactive formulas
// recompute on the next frame, marking the control as user-edited.
func (s *deepViewStore) setValue(cardKey, inputID string, v deepui.Value) {
	if s == nil || inputID == "" {
		return
	}
	st := s.cards[cardKey]
	if st == nil {
		st = newDeepViewCardState()
		if s.cards == nil {
			s.cards = map[string]*deepViewCardState{}
		}
		s.cards[cardKey] = st
	}
	s.touchCard(st)
	st.recordUserEdit(inputID, v)
}

func (s *deepViewStore) loadLocalBitmap(src string) *ui.Bitmap {
	src = strings.TrimSpace(src)
	if src == "" || strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") || strings.HasPrefix(src, "data:") {
		return nil
	}
	if s.images == nil {
		s.images = map[string]*ui.Bitmap{}
	}
	if bmp, cached := s.images[src]; cached {
		return bmp
	}
	path := src
	if !filepath.IsAbs(path) && s.workspaceDir != "" {
		base := filepath.Clean(s.workspaceDir)
		candidate := filepath.Clean(filepath.Join(base, path))
		if rel, err := filepath.Rel(base, candidate); err == nil && !strings.HasPrefix(rel, "..") {
			path = candidate
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.images[src] = nil
		return nil
	}
	bmp, err := ui.DecodeBitmap(data)
	if err != nil {
		s.images[src] = nil
		return nil
	}
	s.images[src] = bmp
	return bmp
}

type dvTones struct {
	warn        ui.Color
	warnSoft    ui.Color
	successSoft ui.Color
}

func dvTonesFor(colors palette) dvTones {
	if colors.Dark {
		return dvTones{
			warn:        ui.Hex("#e0a84b"),
			warnSoft:    ui.Hex("#e0a84b").Alpha(0.16),
			successSoft: colors.Success.Alpha(0.14),
		}
	}
	return dvTones{
		warn:        ui.Hex("#8a5a10"),
		warnSoft:    ui.Hex("#b07014").Alpha(0.12),
		successSoft: colors.Success.Alpha(0.10),
	}
}

// renderDeepUICard parses src with deepui.Parse and renders a native card in
// Dorothy's paper-and-brass palette. onFillDraft is called (never auto-send)
// when the user clicks an Options button or Submit button.
func renderDeepUICard(c *ui.Context, store *deepViewStore, cardKey, src string, streaming bool, colors palette, onFillDraft func(string)) {
	var onPropose func(DeepViewDraftProposal)
	if onFillDraft != nil {
		onPropose = func(prop DeepViewDraftProposal) {
			if strings.TrimSpace(prop.Text) != "" {
				onFillDraft(prop.Text)
			}
		}
	}
	renderDeepUICardWithContext(c, store, cardKey, src, DeepViewCardScope{
		Streaming: streaming,
		FenceOpen: streaming,
	}, colors, onPropose)
}

// renderDeepUICardWithContext renders a DeepUI card with full GV-02 turn/source
// provenance, compatibility reconciliation, streaming action guards, and
// draft-preserving proposals.
func renderDeepUICardWithContext(c *ui.Context, store *deepViewStore, cardKey, src string, scope DeepViewCardScope, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	if store == nil {
		store = newDeepViewStore()
	}
	if canonical := scope.CanonicalCardKey(); canonical != "" {
		cardKey = canonical
	}
	if cardKey == "" {
		cardKey = "dv-card"
	}
	st := store.cardStateWithScope(cardKey, src, scope)
	doc := st.doc
	isStreaming := scope.Streaming
	actionsDisabled := st.actionsDisabled(isStreaming)

	// Root missing or locally degraded: streaming skeleton or quiet mono fallback.
	if st.degraded || doc == nil || doc.Root == nil {
		renderDeepCardFallbackWithReason(c, cardKey, src, isStreaming, st.aborted, st.degradeReason, colors)
		return
	}

	env := deepui.Env{Values: st.values, Lets: doc.Lets}
	hasCopy := docHasTabularOrChart(doc.Root)
	hasSideDetail := store.onOpenSideDetail != nil
	showHeader := strings.TrimSpace(doc.Title) != "" || hasCopy || hasSideDetail || isStreaming || st.aborted

	ui.Column(c.Key(cardKey)).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(12).
		Clip().
		Children(func() {
			if showHeader {
				renderDeepCardHeader(c, store, st, cardKey, doc, env, hasCopy, hasSideDetail, isStreaming, actionsDisabled, colors)
			}
			ui.Column(c.Key(cardKey + "-body")).
				FillWidth().
				Padding(12).
				Gap(12).
				Children(func() {
					if len(st.invalidated) > 0 {
						renderDeepInvalidatedNotices(c, st, cardKey, actionsDisabled, colors, onProposeDraft)
					}
					renderDeepNode(c, store, st, doc, doc.Root, env, cardKey+"/root", "root", actionsDisabled, colors, onProposeDraft)
				})
		})
}

func renderDeepCardHeader(c *ui.Context, store *deepViewStore, st *deepViewCardState, cardKey string, doc *deepui.Doc, env deepui.Env, hasCopy, hasSideDetail, streaming, actionsDisabled bool, colors palette) {
	ui.Row(c.Key(cardKey+"-head")).
		FillWidth().
		AlignItems(ui.Center).
		Gap(8).
		Padding(9, 8, 9, 12).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Line).
		Children(func() {
			title := strings.TrimSpace(doc.Title)
			if title != "" {
				ui.Text(c, title).
					FontSize(12.5).
					FontWeight(600).
					LineHeight(1.35).
					TextColor(colors.Text).
					Grow(1).
					MinWidth(0)
			} else {
				ui.Spacer(c)
			}
			if streaming {
				renderDeepBadgeParts(c, "生成中", "accent", colors)
			} else if st.aborted {
				renderDeepBadgeParts(c, "已中断", "warn", colors)
			}
			if hasSideDetail {
				tooltip := "在侧边查看详情"
				if actionsDisabled {
					if st.aborted {
						tooltip = "生成已中断，不可展开"
					} else {
						tooltip = "生成完成后可展开"
					}
				}
				if uiIconButton(c, cardKey+"-side-detail", tooltip, iconArrowUpRight, iconBtnSmall, colors, actionsDisabled).Clicked() && !actionsDisabled {
					detailTitle := title
					if detailTitle == "" {
						detailTitle = "卡片详情"
					}
					summary := deepui.RedactSummary(st.src, 600)
					if summary == "" {
						summary = strings.TrimSpace(st.src)
						if len(summary) > 600 {
							summary = truncateRunes(summary, 600)
						}
					}
					store.onOpenSideDetail(cardKey, detailTitle, summary)
				}
			}
			if hasCopy {
				copied := !st.copiedUntil.IsZero() && time.Now().Before(st.copiedUntil)
				ic := iconCopy
				tint := ui.Color{}
				if copied {
					ic = iconCheck
					tint = colors.Success
				}
				if uiIconButtonStyled(c, cardKey+"-copy-md", "复制为 Markdown 表格", ic, iconBtnSmall, colors, false, tint, false).Clicked() {
					md := deepViewMarkdownTable(doc, env)
					c.WriteClipboard(md)
					if store.onCopy != nil {
						store.onCopy(md)
					}
					st.copiedUntil = time.Now().Add(1500 * time.Millisecond)
				}
			}
		})
}

func renderDeepInvalidatedNotices(c *ui.Context, st *deepViewCardState, cardKey string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	ids := make([]string, 0, len(st.invalidated))
	for id := range st.invalidated {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tones := dvTonesFor(colors)
	for _, id := range ids {
		inv := st.invalidated[id]
		invID := id
		invCopy := inv
		ui.Column(c.Key(cardKey+"-inv-"+invID)).
			FillWidth().
			Background(tones.warnSoft).
			Radius(8).
			Padding(8, 10).
			Gap(6).
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(6).Children(func() {
					ui.Icon(c, iconTriangleAlert).FontSize(13).TextColor(tones.warn).Shrink(0)
					ui.Text(c, invCopy.Message).
						FontSize(12).
						LineHeight(1.45).
						TextColor(colors.Text).
						Grow(1).
						MinWidth(0)
				})
				ui.Row(c).FillWidth().Justify(ui.End).Gap(6).Children(func() {
					if !actionsDisabled && onProposeDraft != nil && strings.TrimSpace(invCopy.RecoverableDraft) != "" {
						if uiButton(c, cardKey+"-inv-rec-"+invID, "恢复到草稿", nil, btnGhost, colors, false).Clicked() {
							onProposeDraft(DeepViewDraftProposal{
								Text:        invCopy.RecoverableDraft,
								SourceLabel: "失效输入恢复",
								CardKey:     cardKey,
								Kind:        "recovery",
							})
							delete(st.invalidated, invID)
						}
					}
					if uiButton(c, cardKey+"-inv-dismiss-"+invID, "忽略", nil, btnGhost, colors, false).Clicked() {
						delete(st.invalidated, invID)
					}
				})
			})
	}
}

func renderDeepCardFallback(c *ui.Context, cardKey, src string, streaming bool, colors palette) {
	renderDeepCardFallbackWithReason(c, cardKey, src, streaming, false, "", colors)
}

func renderDeepCardFallbackWithReason(c *ui.Context, cardKey, src string, streaming, aborted bool, reason string, colors palette) {
	ui.Column(c.Key(cardKey + "-fallback")).
		FillWidth().
		Background(colors.Surface).
		Border(1, colors.Line).
		Radius(12).
		Padding(12).
		Gap(8).
		Clip().
		Children(func() {
			if streaming && reason == "" {
				ui.Box(c).FillWidth().Height(14).Radius(5).Background(colors.Surface2)
				ui.Box(c).WidthPercent(72).Height(38).Radius(7).Background(colors.Surface2)
				return
			}
			if strings.TrimSpace(reason) != "" || aborted {
				notice := strings.TrimSpace(reason)
				if notice == "" && aborted {
					notice = "生成已中断，保留可读文本"
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Icon(c, iconInfo).FontSize(13).TextColor(colors.Text3).Shrink(0)
					ui.Text(c, notice).FontSize(12).TextColor(colors.Text2).Grow(1).MinWidth(0)
				})
			}
			preview := strings.TrimSpace(src)
			if preview == "" {
				preview = "（空视图）"
			} else if utf8.RuneCountInString(preview) > 600 {
				preview = truncateRunes(preview, 600) + fmt.Sprintf("\n…（已截断，共 %d 字节）", len(src))
			}
			ui.Column(c).
				FillWidth().
				Background(colors.Canvas).
				Radius(8).
				Padding(9, 10).
				Children(func() {
					ui.Text(c, preview).
						Font(fontMono).
						FontSize(11.5).
						LineHeight(1.5).
						TextColor(colors.Text2)
				})
		})
}

func renderDeepNode(c *ui.Context, store *deepViewStore, st *deepViewCardState, doc *deepui.Doc, node *deepui.Node, env deepui.Env, pathKey, relPath string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	if node == nil {
		return
	}
	switch node.Type {
	case deepui.TypeStack:
		ui.Column(c.Key(pathKey)).FillWidth().Gap(10).Children(func() {
			for i, child := range node.Children {
				renderDeepNode(c, store, st, doc, child, env, fmt.Sprintf("%s/s%d", pathKey, i), fmt.Sprintf("%s/s%d", relPath, i), actionsDisabled, colors, onProposeDraft)
			}
		})

	case deepui.TypeRow:
		ui.Row(c.Key(pathKey)).FillWidth().Gap(8).AlignItems(ui.Stretch).Children(func() {
			for i, child := range node.Children {
				childNode := child
				childKey := fmt.Sprintf("%s/r%d", pathKey, i)
				childRel := fmt.Sprintf("%s/r%d", relPath, i)
				ui.Column(c.Key(childKey+"-slot")).Grow(1).MinWidth(0).Children(func() {
					renderDeepNode(c, store, st, doc, childNode, env, childKey, childRel, actionsDisabled, colors, onProposeDraft)
				})
			}
		})

	case deepui.TypeTabs:
		renderDeepTabs(c, store, st, doc, node, env, pathKey, relPath, actionsDisabled, colors, onProposeDraft)

	case deepui.TypeText:
		renderDeepText(c, node, env, pathKey, colors)

	case deepui.TypeCallout:
		renderDeepCallout(c, node, env, pathKey, colors)

	case deepui.TypeBadge:
		renderDeepBadge(c, node, env, colors)

	case deepui.TypeMetric:
		renderDeepMetric(c, node, env, pathKey, colors)

	case deepui.TypeProgress:
		renderDeepProgress(c, node, env, pathKey, colors)

	case deepui.TypeTable:
		renderDeepTable(c, st, doc, node, env, pathKey, relPath, actionsDisabled, colors, onProposeDraft)

	case deepui.TypeChart:
		renderDeepChart(c, node, env, pathKey, colors)

	case deepui.TypeSteps:
		renderDeepSteps(c, st, doc, node, env, pathKey, relPath, colors)

	case deepui.TypeSources:
		renderDeepSources(c, node, pathKey, colors)

	case deepui.TypeImage:
		renderDeepImage(c, store, node, env, pathKey, colors)

	case deepui.TypeFlow:
		renderDeepFlow(c, node, env, pathKey, colors)

	case deepui.TypeSlider:
		renderDeepSlider(c, st, node, env, pathKey, relPath, colors)

	case deepui.TypeNumber:
		renderDeepNumber(c, st, node, env, pathKey, colors)

	case deepui.TypeChoice:
		renderDeepChoice(c, st, node, env, pathKey, colors)

	case deepui.TypeToggle:
		renderDeepToggle(c, st, node, env, pathKey, relPath, colors)

	case deepui.TypeInput:
		renderDeepInput(c, st, node, env, pathKey, relPath, colors)

	case deepui.TypeOptions:
		renderDeepOptions(c, st, node, pathKey, actionsDisabled, colors, onProposeDraft)

	case deepui.TypeSubmit:
		renderDeepSubmit(c, st, doc, node, env, pathKey, actionsDisabled, colors, onProposeDraft)

	case deepui.TypePlaceholder:
		renderDeepPlaceholder(c, node, pathKey, colors)

	case deepui.TypeMath, deepui.TypeMap:
		renderDeepUnsupported(c, node, pathKey, colors)
	}
}

// --- Layout ---

func renderDeepTabs(c *ui.Context, store *deepViewStore, st *deepViewCardState, doc *deepui.Doc, node *deepui.Node, env deepui.Env, pathKey, relPath string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	if len(node.Children) == 0 {
		return
	}
	stateKey := stableNodeStateKey(doc, node, relPath)
	selPtr := st.tabSelected[stateKey]
	if selPtr == nil {
		v := 0
		selPtr = &v
		st.tabSelected[stateKey] = selPtr
	}
	if *selPtr < 0 || *selPtr >= len(node.Children) {
		*selPtr = 0
	}

	labels := make([]string, len(node.Children))
	for i, ch := range node.Children {
		lbl := strings.TrimSpace(ch.Label)
		if lbl == "" {
			lbl = fmt.Sprintf("标签 %d", i+1)
		}
		labels[i] = lbl
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(10).Children(func() {
		if strings.TrimSpace(node.Label) != "" {
			ui.Text(c, node.Label).FontSize(12).FontWeight(500).TextColor(colors.Text2)
		}
		uiSegmentedControl(c, pathKey+"-seg", selPtr, labels, nil, colors)
		idx := *selPtr
		if idx >= 0 && idx < len(node.Children) {
			renderDeepNode(c, store, st, doc, node.Children[idx], env, fmt.Sprintf("%s/t%d", pathKey, idx), fmt.Sprintf("%s/t%d", relPath, idx), actionsDisabled, colors, onProposeDraft)
		}
	})
}

// --- Display ---

func renderDeepText(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	text := resolveString(node.Text, env)
	tone := strings.ToLower(strings.TrimSpace(resolveString(node.Tone, env)))
	tones := dvTonesFor(colors)
	fg := colors.Text
	switch tone {
	case "muted":
		fg = colors.Text2
	case "dim", "subtle":
		fg = colors.Text3
	case "accent", "info":
		fg = colors.Accent
	case "good", "success":
		fg = colors.Success
	case "warn", "warning":
		fg = tones.warn
	case "bad", "danger", "error":
		fg = colors.Danger
	}
	ui.Text(c.Key(pathKey), text).
		FontSize(13).
		LineHeight(1.55).
		TextColor(fg)
}

func renderDeepCallout(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	text := resolveString(node.Text, env)
	tone := strings.ToLower(strings.TrimSpace(resolveString(node.Tone, env)))
	tones := dvTonesFor(colors)

	bg := colors.AccentSoft
	ic := iconLightbulb
	icCol := colors.Accent

	switch tone {
	case "info":
		bg = colors.AccentSoft
		ic = iconInfo
		icCol = colors.Accent
	case "good", "success":
		bg = tones.successSoft
		ic = iconCircleCheck
		icCol = colors.Success
	case "warn", "warning":
		bg = tones.warnSoft
		ic = iconTriangleAlert
		icCol = tones.warn
	case "bad", "danger", "error":
		bg = colors.DangerSoft
		ic = iconCircleAlert
		icCol = colors.Danger
	}

	ui.Row(c.Key(pathKey)).
		FillWidth().
		AlignItems(ui.Start).
		Gap(8).
		Padding(9, 11).
		Radius(9).
		Background(bg).
		Children(func() {
			ui.Box(c).Margin(2, 0, 0, 0).Shrink(0).Children(func() {
				ui.Icon(c, ic).FontSize(14).TextColor(icCol)
			})
			ui.Text(c, text).
				FontSize(12.5).
				LineHeight(1.5).
				TextColor(colors.Text).
				Grow(1).
				MinWidth(0)
		})
}

func renderDeepBadge(c *ui.Context, node *deepui.Node, env deepui.Env, colors palette) {
	text := resolveString(node.Text, env)
	tone := strings.ToLower(strings.TrimSpace(resolveString(node.Tone, env)))
	renderDeepBadgeParts(c, text, tone, colors)
}

func renderDeepBadgeParts(c *ui.Context, text, tone string, colors palette) {
	tones := dvTonesFor(colors)
	bg := colors.Surface2
	fg := colors.Text2
	switch tone {
	case "good", "success":
		bg = tones.successSoft
		fg = colors.Success
	case "warn", "warning":
		bg = tones.warnSoft
		fg = tones.warn
	case "bad", "danger", "error":
		bg = colors.DangerSoft
		fg = colors.Danger
	case "accent", "info":
		bg = colors.AccentSoft
		fg = colors.Accent
	}
	ui.Row(c).
		Height(19).
		PaddingX(7).
		Radius(5).
		Background(bg).
		Center().
		Shrink(0).
		Children(func() {
			ui.Text(c, text).
				FontSize(11).
				FontWeight(500).
				LineHeight(1).
				TextColor(fg).
				NoWrap()
		})
}

func renderDeepMetric(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	val, _ := node.Value.Resolve(env)
	valStr := formatDisplayValue(val)
	tone := strings.ToLower(strings.TrimSpace(resolveString(node.Tone, env)))
	tones := dvTonesFor(colors)

	valColor := colors.Text
	switch tone {
	case "accent", "info":
		valColor = colors.Accent
	case "good", "success":
		valColor = colors.Success
	case "warn", "warning":
		valColor = tones.warn
	case "bad", "danger", "error":
		valColor = colors.Danger
	}

	deltaText := ""
	if node.Delta.IsSet() {
		dv, _ := node.Delta.Resolve(env)
		if dv.Kind == deepui.ValNumber {
			prefix := ""
			if dv.Num > 0 {
				prefix = "+"
			}
			deltaText = prefix + formatGroupedFloat(dv.Num)
		} else {
			deltaText = dv.String()
		}
		if node.DeltaLabel != "" {
			if deltaText != "" {
				deltaText += " " + node.DeltaLabel
			} else {
				deltaText = node.DeltaLabel
			}
		}
	} else if node.DeltaLabel != "" {
		deltaText = node.DeltaLabel
	}

	deltaColor := colors.Text3
	switch strings.ToLower(strings.TrimSpace(node.DeltaTone)) {
	case "good", "success":
		deltaColor = colors.Success
	case "bad", "danger", "error":
		deltaColor = colors.Danger
	case "warn", "warning":
		deltaColor = tones.warn
	case "accent":
		deltaColor = colors.Accent
	}

	caption := ""
	if node.Caption.IsSet() {
		caption = resolveString(node.Caption, env)
	}

	ui.Column(c.Key(pathKey)).
		FillWidth().
		Background(colors.Canvas).
		Radius(9).
		Padding(8, 10).
		Gap(2).
		Children(func() {
			if node.Label != "" {
				ui.Text(c, node.Label).
					FontSize(11.5).
					LineHeight(1.3).
					TextColor(colors.Text2).
					MaxLines(1).
					Ellipsis("…")
			}
			ui.Row(c).FillWidth().AlignItems(ui.End).Gap(3).Children(func() {
				ui.Text(c, valStr).
					FontSize(19).
					FontWeight(600).
					LineHeight(1.25).
					TextColor(valColor).
					FontFeatures("tnum").
					NoWrap()
				if node.Unit != "" {
					ui.Text(c, node.Unit).
						FontSize(11.5).
						LineHeight(1.3).
						TextColor(colors.Text3).
						Margin(0, 0, 2, 0).
						NoWrap()
				}
				if len(node.Trend) >= 2 {
					ui.Spacer(c)
					trendVals := node.Trend
					trendCol := colors.Accent
					if valColor != colors.Text {
						trendCol = valColor
					}
					ui.Box(c).Size(44, 18).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
						drawMiniSparkline(p, r, trendVals, trendCol)
					})
				}
			})
			if deltaText != "" {
				ui.Text(c, deltaText).
					FontSize(11).
					LineHeight(1.35).
					TextColor(deltaColor).
					FontFeatures("tnum")
			}
			if caption != "" {
				ui.Text(c, caption).
					FontSize(11).
					LineHeight(1.35).
					TextColor(colors.Text3)
			}
		})
}

func renderDeepProgress(c *ui.Context, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	tones := dvTonesFor(colors)
	toneCol := func(t string) ui.Color {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "good", "success":
			return colors.Success
		case "warn", "warning":
			return tones.warn
		case "bad", "danger", "error":
			return colors.Danger
		case "muted", "neutral":
			return colors.Text3
		default:
			return colors.Accent
		}
	}

	barColor := toneCol(resolveString(node.Tone, env))

	pct := 0.0
	if node.Percent.IsSet() {
		pct = resolveFloat(node.Percent, env, 0)
	} else if node.Value.IsSet() {
		v := resolveFloat(node.Value, env, 0)
		mx := resolveFloat(node.Max, env, 100)
		if mx > 0 {
			pct = v / mx * 100
		}
	}
	pct = max(0, min(100, pct))

	valLabel := ""
	if node.ValueLabel.IsSet() {
		valLabel = resolveString(node.ValueLabel, env)
	} else {
		valLabel = fmt.Sprintf("%.0f%%", math.Round(pct))
	}

	if strings.EqualFold(node.Variant, "ring") {
		ui.Row(c.Key(pathKey)).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
			pctVal := float32(pct / 100)
			ringCol := barColor
			trackCol := colors.Surface2
			txtCol := colors.Text
			centerText := valLabel
			ui.Box(c).Size(58, 58).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
				cx, cy := r.X+r.W/2, r.Y+r.H/2
				rad := min(r.W, r.H)/2 - 4
				var track ui.Path
				track.Circle(cx, cy, rad)
				p.StrokePath(&track, 5, trackCol)

				if pctVal > 0 {
					var arc ui.Path
					arc.Cap(ui.RoundCap)
					a0 := -math.Pi / 2
					a1 := a0 + float64(pctVal)*2*math.Pi
					steps := max(8, int(math.Ceil(float64(pctVal)*48)))
					for i := 0; i <= steps; i++ {
						a := a0 + (a1-a0)*float64(i)/float64(steps)
						x := cx + rad*float32(math.Cos(a))
						y := cy + rad*float32(math.Sin(a))
						if i == 0 {
							arc.MoveTo(x, y)
						} else {
							arc.LineTo(x, y)
						}
					}
					p.StrokePath(&arc, 5, ringCol)
				}
				tl := ui.ShapeText(centerText, ui.Font{Family: fontUI, Size: 12, Weight: 600, Features: "tnum"}, 0)
				tw, th := tl.Size()
				p.TextLayout(tl, cx-tw/2, cy-th/2, txtCol)
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				if node.Label != "" {
					ui.Text(c, node.Label).FontSize(12.5).FontWeight(500).TextColor(colors.Text)
				}
				ui.Text(c, valLabel).FontSize(11.5).TextColor(colors.Text3).FontFeatures("tnum")
			})
		})
		return
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		if node.Label != "" || valLabel != "" {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
				if node.Label != "" {
					ui.Text(c, node.Label).FontSize(12).TextColor(colors.Text2).Grow(1).MinWidth(0)
				} else {
					ui.Spacer(c)
				}
				if len(node.Segments) == 0 || node.ValueLabel.IsSet() {
					ui.Text(c, valLabel).FontSize(12).FontWeight(600).TextColor(colors.Text).FontFeatures("tnum").NoWrap()
				}
			})
		}

		if len(node.Segments) > 0 {
			type segResolved struct {
				label string
				val   float64
				col   ui.Color
			}
			paletteSeq := []ui.Color{colors.Accent, colors.Success, tones.warn, colors.Text3, colors.Danger}
			segs := make([]segResolved, 0, len(node.Segments))
			total := 0.0
			for i, sg := range node.Segments {
				v := max(0, resolveFloat(sg.Value, env, 0))
				col := paletteSeq[i%len(paletteSeq)]
				if sg.Tone != "" {
					col = toneCol(sg.Tone)
				}
				segs = append(segs, segResolved{sg.Label, v, col})
				total += v
			}
			ui.Row(c).FillWidth().Height(8).Radius(4).Background(colors.Surface2).Gap(1).Clip().Children(func() {
				if total > 0 {
					for _, sg := range segs {
						if sg.val <= 0 {
							continue
						}
						ui.Box(c).FillHeight().Grow(float32(sg.val)).Background(sg.col)
					}
				}
			})
			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				for _, sg := range segs {
					ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
						uiDot(c, sg.col, 6)
						lbl := sg.label
						if total > 0 {
							lbl = fmt.Sprintf("%s %.0f%%", sg.label, sg.val/total*100)
						}
						ui.Text(c, lbl).FontSize(11).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
					})
				}
			})
			return
		}

		ui.Box(c).FillWidth().Height(6).Radius(3).Background(colors.Surface2).Clip().Children(func() {
			if pct > 0 {
				ui.Box(c).FillHeight().WidthPercent(float32(pct)).Radius(3).Background(barColor)
			}
		})
	})
}

func renderDeepSteps(c *ui.Context, st *deepViewCardState, doc *deepui.Doc, node *deepui.Node, env deepui.Env, pathKey, relPath string, colors palette) {
	items := node.StepItems
	if len(items) == 0 {
		return
	}
	stateKey := stableNodeStateKey(doc, node, relPath)
	collapsed := node.Collapsible && len(items) > 3 && !st.stepsExpanded[stateKey]
	visibleCount := len(items)
	if collapsed {
		visibleCount = 3
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(0).Children(func() {
		for i := 0; i < visibleCount; i++ {
			item := items[i]
			status := strings.ToLower(strings.TrimSpace(resolveString(item.Status, env)))
			if status == "" {
				status = "pending"
			}
			detail := resolveString(item.Detail, env)
			tm := resolveString(item.Time, env)
			isLast := i == visibleCount-1
			padBottom := float32(10)
			if isLast {
				padBottom = 0
			}

			ui.Row(c.Key(fmt.Sprintf("%s/st%d", pathKey, i))).
				FillWidth().
				AlignItems(ui.Stretch).
				Gap(8).
				Children(func() {
					// Rail + 18px status circle painted directly so the connector reaches the next step seamlessly.
					stStatus := status
					drawRail := !isLast
					ui.Box(c).Width(18).MinHeight(18).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
						cx := r.X + 9
						cy := r.Y + 9
						if drawRail && r.H > 18 {
							p.Line(cx, r.Y+18, cx, r.Y+r.H, 1, colors.LineStrong)
						}
						dotRect := ui.Rect{X: r.X, Y: r.Y, W: 18, H: 18}
						switch stStatus {
						case "done", "complete", "completed":
							p.Fill(dotRect, colors.Success, 9)
							var chk ui.Path
							chk.Cap(ui.RoundCap).Join(ui.RoundJoin)
							chk.MoveTo(cx-3.8, cy+0.2).LineTo(cx-1.0, cy+3.0).LineTo(cx+4.0, cy-2.6)
							p.StrokePath(&chk, 1.7, colors.OnAccent)
						case "active", "running", "in_progress":
							p.Fill(dotRect, colors.Surface, 9)
							p.Stroke(dotRect, colors.Accent, 9, 1.5)
							p.Fill(ui.Rect{X: cx - 3, Y: cy - 3, W: 6, H: 6}, colors.Accent, 3)
						case "blocked", "error", "failed", "bad":
							p.Fill(dotRect, colors.Surface, 9)
							p.Stroke(dotRect, colors.Danger, 9, 1.5)
							p.Fill(ui.Rect{X: cx - 3, Y: cy - 3, W: 6, H: 6}, colors.Danger, 3)
						default:
							p.Fill(dotRect, colors.Surface, 9)
							p.Stroke(dotRect, colors.LineStrong, 9, 1.5)
						}
					})

					lbColor := colors.Text
					if status == "pending" {
						lbColor = colors.Text3
					}
					ui.Column(c).Grow(1).MinWidth(0).Padding(0, 0, padBottom, 0).Gap(1).Children(func() {
						ui.Text(c, item.Label).
							FontSize(12.5).
							LineHeight(1.45).
							TextColor(lbColor)
						if detail != "" {
							ui.Text(c, detail).
								FontSize(11.5).
								LineHeight(1.4).
								TextColor(colors.Text3)
						}
					})

					if tm != "" {
						ui.Box(c).Padding(1, 0, padBottom, 0).Shrink(0).Children(func() {
							ui.Text(c, tm).
								FontSize(11).
								LineHeight(1.45).
								TextColor(colors.Text3).
								FontFeatures("tnum").
								NoWrap()
						})
					}
				})
		}

		if node.Collapsible && len(items) > 3 {
			toggleLbl := fmt.Sprintf("展开全部 %d 步", len(items))
			if st.stepsExpanded[stateKey] {
				toggleLbl = "收起步骤"
			}
			btn := ui.ButtonBase(c.Key(pathKey + "-toggle")).
				Height(24).
				PaddingX(8).
				Margin(6, 0, 0, 26).
				Radius(6).
				Cursor(ui.CursorPointer).
				AlignItems(ui.Center).
				Transition(uiColorTransition)
			fg := colors.Text2
			if btn.Hovered() {
				btn.Background(colors.Hover)
				fg = colors.Text
			}
			btn.Children(func() {
				ui.Text(c, toggleLbl).FontSize(11.5).TextColor(fg).NoWrap()
			})
			if btn.Clicked() {
				st.stepsExpanded[stateKey] = !st.stepsExpanded[stateKey]
			}
		}
	})
}

func renderDeepSources(c *ui.Context, node *deepui.Node, pathKey string, colors palette) {
	if len(node.SourceItems) == 0 {
		return
	}
	ui.Column(c.Key(pathKey)).FillWidth().Gap(4).Children(func() {
		for i, src := range node.SourceItems {
			item := src
			domain := extractDomain(item.URL)
			btn := ui.ButtonBase(c.Key(fmt.Sprintf("%s/src%d", pathKey, i))).
				FillWidth().
				Padding(5, 8).
				Radius(7).
				Gap(6).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			fg := colors.Text
			if btn.Hovered() || btn.Pressed() {
				btn.Background(colors.Hover)
				fg = colors.Accent
			}
			btn.Children(func() {
				if node.Numbered {
					ui.Text(c, fmt.Sprintf("%d.", i+1)).
						FontSize(11.5).
						TextColor(colors.Text3).
						FontFeatures("tnum").
						NoWrap().
						Shrink(0)
				}
				lbl := item.Label
				if lbl == "" {
					lbl = item.URL
				}
				ui.Text(c, lbl).
					FontSize(12.5).
					TextColor(fg).
					Grow(1).
					MinWidth(0).
					MaxLines(1).
					Ellipsis("…")
				if domain != "" && domain != lbl {
					ui.Text(c, domain).
						FontSize(11).
						TextColor(colors.Text3).
						NoWrap().
						Shrink(0)
				}
				ui.Icon(c, iconArrowUpRight).FontSize(12).TextColor(colors.Text3).Shrink(0)
			})
			if btn.Clicked() && isSafeExternalURL(item.URL) {
				c.OpenURL(item.URL)
			}
		}
	})
}

func renderDeepImage(c *ui.Context, store *deepViewStore, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	caption := resolveString(node.Caption, env)
	bmp := store.loadLocalBitmap(node.Src)

	ui.Column(c.Key(pathKey)).FillWidth().Gap(5).Children(func() {
		if bmp != nil {
			ui.Box(c).
				FillWidth().
				Height(180).
				Radius(9).
				Background(colors.Canvas).
				Border(1, colors.Line).
				Clip().
				Children(func() {
					ui.Image(c, bmp).Fill().Fit(ui.Contain)
				})
		} else {
			ui.Column(c).
				FillWidth().
				Background(colors.Canvas).
				Border(1, colors.Line).
				Radius(9).
				Padding(12).
				Gap(3).
				Children(func() {
					alt := strings.TrimSpace(node.Alt)
					if alt == "" {
						alt = filepath.Base(node.Src)
					}
					if alt == "" || alt == "." {
						alt = "图片"
					}
					ui.Text(c, alt).FontSize(12.5).FontWeight(500).TextColor(colors.Text)
					if node.Src != "" {
						ui.Text(c, node.Src).Font(fontMono).FontSize(11).TextColor(colors.Text3).MaxLines(1).Ellipsis("…")
					}
				})
		}
		if caption != "" {
			ui.Text(c, caption).FontSize(11.5).TextColor(colors.Text3)
		}
	})
}

// --- Table ---

func renderDeepTable(c *ui.Context, st *deepViewCardState, doc *deepui.Doc, node *deepui.Node, env deepui.Env, pathKey, relPath string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	cols := node.Columns
	if len(cols) == 0 {
		return
	}
	st.ensureMaps()
	tableKey := stableNodeStateKey(doc, node, relPath)

	// Build resolved row representations and track numeric alignment + bar maxima.
	type resolvedCell struct {
		val     deepui.Value
		text    string
		badge   *deepui.Node
		num     float64
		hasNum  bool
		unknown bool
		spark   []float64
	}

	resolved := make([][]resolvedCell, len(node.Rows))
	colAllNum := make([]bool, len(cols))
	colHasVal := make([]bool, len(cols))
	colBarMax := make([]float64, len(cols))
	for ci := range cols {
		colAllNum[ci] = true
	}

	for ri, row := range node.Rows {
		resolved[ri] = make([]resolvedCell, len(cols))
		for ci := range cols {
			if ci >= len(row) {
				resolved[ri][ci] = resolvedCell{unknown: true, text: "未知"}
				continue
			}
			cell := row[ci]
			if cell.Badge != nil {
				bt := resolveString(cell.Badge.Text, env)
				resolved[ri][ci] = resolvedCell{
					badge:   cell.Badge,
					text:    bt,
					unknown: strings.TrimSpace(bt) == "",
				}
				colAllNum[ci] = false
				continue
			}
			v, err := cell.Value.Resolve(env)
			rc := resolvedCell{val: v}
			if err != nil || v.Kind == deepui.ValNull {
				rc.unknown = true
				rc.text = "未知"
				resolved[ri][ci] = rc
				continue
			}
			if v.Kind == deepui.ValNumber {
				if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
					rc.unknown = true
					rc.text = "未知"
					resolved[ri][ci] = rc
					continue
				}
				rc.num = v.Num
				rc.hasNum = true
				colHasVal[ci] = true
				if math.Abs(v.Num) > colBarMax[ci] {
					colBarMax[ci] = math.Abs(v.Num)
				}
			} else if v.Kind == deepui.ValList {
				for _, el := range v.List {
					if el.Kind == deepui.ValNumber {
						rc.spark = append(rc.spark, el.Num)
					}
				}
				colAllNum[ci] = false
			} else if v.Kind == deepui.ValString {
				s := strings.TrimSpace(v.Str)
				if s != "" {
					colHasVal[ci] = true
					if !(strings.HasPrefix(s, "¥") || strings.HasPrefix(s, "$") || strings.HasPrefix(s, "€") || strings.HasPrefix(s, "£")) {
						colAllNum[ci] = false
					}
				}
			}
			rc.text = formatTableCell(v, cols[ci])
			resolved[ri][ci] = rc
		}
	}

	// Determine right-aligned columns and proportional grid tracks.
	colNumeric := make([]bool, len(cols))
	tracks := make([]ui.Track, len(cols))
	for ci, col := range cols {
		fmtKind := strings.ToLower(strings.TrimSpace(col.Format))
		switch fmtKind {
		case "number", "currency", "percent":
			colNumeric[ci] = true
		case "badge", "bar", "sparkline":
			colNumeric[ci] = false
		default:
			colNumeric[ci] = colHasVal[ci] && colAllNum[ci]
		}

		maxRunes := utf8.RuneCountInString(col.Label)
		for ri := range resolved {
			if l := utf8.RuneCountInString(resolved[ri][ci].text); l > maxRunes {
				maxRunes = l
			}
		}
		weight := float32(max(4, min(14, maxRunes)))
		if ci == 0 {
			weight = max(weight, 8) * 1.15
		}
		if fmtKind == "bar" || fmtKind == "sparkline" {
			weight = max(weight, 7)
		}
		tracks[ci] = ui.Fr(weight)
	}

	// Client-local column filter (zero model calls, zero queries).
	filterColKey := strings.TrimSpace(st.tableFilterCol[tableKey])
	rawFilterVal := st.tableFilterVal[tableKey]
	filterVal := strings.TrimSpace(rawFilterVal)
	filterColIdx := -1
	if filterColKey != "" {
		for ci, col := range cols {
			if strings.EqualFold(col.Key, filterColKey) || strings.EqualFold(col.Label, filterColKey) {
				filterColIdx = ci
				break
			}
		}
	}

	matchesCell := func(rc resolvedCell, needle string) bool {
		if needle == "" {
			return true
		}
		lowerNeedle := strings.ToLower(needle)
		if rc.unknown {
			return lowerNeedle == "unknown" || needle == "未知"
		}
		return strings.Contains(strings.ToLower(strings.TrimSpace(rc.text)), lowerNeedle)
	}

	rowOrder := make([]int, 0, len(node.Rows))
	for ri := range node.Rows {
		if filterVal != "" {
			if filterColIdx >= 0 {
				if !matchesCell(resolved[ri][filterColIdx], filterVal) {
					continue
				}
			} else {
				matched := false
				for ci := range cols {
					if matchesCell(resolved[ri][ci], filterVal) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
		}
		rowOrder = append(rowOrder, ri)
	}

	// Optional client-local sorting (unknown cells always sort deterministically after known values).
	sortCol, hasSort := st.sortCol[tableKey]
	if !hasSort {
		sortCol = -1
	}
	sortAsc := st.sortAsc[tableKey]
	if node.Sortable && sortCol >= 0 && sortCol < len(cols) {
		sort.SliceStable(rowOrder, func(a, b int) bool {
			ca := resolved[rowOrder[a]][sortCol]
			cb := resolved[rowOrder[b]][sortCol]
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
			if sortAsc {
				return less
			}
			return !less
		})
	}

	hlSet := map[int]bool{}
	for _, rIdx := range node.HighlightRows {
		hlSet[rIdx] = true
	}

	selRowIdx, hasSelRow := st.selectedRows[tableKey]
	if hasSelRow && (selRowIdx < 0 || selRowIdx >= len(node.Rows)) {
		delete(st.selectedRows, tableKey)
		delete(st.selectedRowRefs, tableKey)
		hasSelRow = false
	}

	caption := ""
	if node.Caption.IsSet() {
		caption = resolveString(node.Caption, env)
	}

	filterInputPtr := st.tableFilterInput[tableKey]
	if filterInputPtr == nil {
		v := rawFilterVal
		filterInputPtr = &v
		st.tableFilterInput[tableKey] = filterInputPtr
	} else {
		*filterInputPtr = rawFilterVal
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(0).Children(func() {
		// Compact local filter bar for sortable or actively filtered tables.
		if node.Sortable || st.tableFilterOpen[tableKey] || filterVal != "" {
			ui.Row(c.Key(pathKey+"-filter-bar")).
				FillWidth().
				AlignItems(ui.Center).
				Gap(6).
				Margin(0, 0, 6, 0).
				Children(func() {
					filterBox := ui.Row(c.Key(pathKey + "-filter-box")).
						Grow(1).
						MinWidth(0).
						Height(26).
						PaddingX(8).
						Radius(7).
						Background(colors.Canvas).
						Border(1, colors.Line).
						AlignItems(ui.Center)
					filterBox.Children(func() {
						in := ui.TextInputBase(c.Key(pathKey+"-filter-in"), filterInputPtr).
							Grow(1).
							Placeholder("本地筛选表格…").
							FontSize(11.5).
							TextColor(colors.Text)
						in.Label("本地筛选表格")
					})
					if *filterInputPtr != rawFilterVal {
						st.tableFilterVal[tableKey] = *filterInputPtr
					}
					if filterVal != "" {
						if uiButton(c, pathKey+"-filter-clear", "清除筛选", nil, btnGhost, colors, false).Clicked() {
							st.tableFilterVal[tableKey] = ""
							st.tableFilterCol[tableKey] = ""
							*filterInputPtr = ""
						}
					}
				})
		}

		// Header row.
		ui.Grid(c.Key(pathKey+"-hdr")).
			FillWidth().
			ColumnTracks(tracks...).
			Gap(8).
			Padding(0, 4, 6, 4).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Line).
			Children(func() {
				for ci, col := range cols {
					colIdx := ci
					lbl := col.Label
					if lbl == "" {
						lbl = col.Key
					}
					if node.Sortable && sortCol == colIdx {
						if sortAsc {
							lbl += " ↑"
						} else {
							lbl += " ↓"
						}
					}
					align := ui.Start
					if colNumeric[colIdx] {
						align = ui.End
					}
					if node.Sortable {
						btn := ui.ButtonBase(c.Key(fmt.Sprintf("%s-sort-%d", pathKey, colIdx))).
							FillWidth().
							Justify(align).
							AlignItems(ui.Center).
							Cursor(ui.CursorPointer)
						btn.Children(func() {
							ui.Text(c, lbl).FontSize(11.5).FontWeight(500).TextColor(colors.Text3).NoWrap()
						})
						if btn.Clicked() {
							if sortCol == colIdx {
								st.sortAsc[tableKey] = !st.sortAsc[tableKey]
							} else {
								st.sortCol[tableKey] = colIdx
								st.sortAsc[tableKey] = true
							}
						}
					} else {
						ui.Row(c).FillWidth().Justify(align).AlignItems(ui.Center).Children(func() {
							ui.Text(c, lbl).FontSize(11.5).FontWeight(500).TextColor(colors.Text3).NoWrap()
						})
					}
				}
			})

		// Empty filtered state.
		if len(rowOrder) == 0 && len(node.Rows) > 0 {
			ui.Row(c.Key(pathKey+"-empty")).FillWidth().Padding(10, 4).Justify(ui.Center).Children(func() {
				ui.Text(c, "当前筛选条件下无匹配记录").FontSize(12).TextColor(colors.Text3)
			})
		}

		// Data rows (clickable for local row selection / quoting).
		for displayIdx, origIdx := range rowOrder {
			rowOrigIdx := origIdx
			isHL := hlSet[rowOrigIdx]
			isSel := hasSelRow && selRowIdx == rowOrigIdx
			isLast := displayIdx == len(rowOrder)-1
			rowBtn := ui.ButtonBase(c.Key(fmt.Sprintf("%s-r%d", pathKey, rowOrigIdx))).
				FillWidth().
				Cursor(ui.CursorPointer).
				Transition(uiColorTransition)
			if isSel {
				rowBtn.Background(colors.AccentSoft)
			} else if isHL {
				rowBtn.Background(colors.AccentSoft)
			} else if rowBtn.Hovered() {
				rowBtn.Background(colors.Hover)
			}
			if !isLast {
				rowBtn.BorderWidth(0, 0, 1, 0).BorderColor(colors.Line)
			}
			leftPad := float32(4)
			if isHL || isSel {
				leftPad = 8
			}
			rowBtn.Children(func() {
				if isHL || isSel {
					ui.Box(c).Absolute().Left(0).Top(0).Bottom(0).Width(2).Background(colors.Accent)
				}
				ui.Grid(c).
					FillWidth().
					ColumnTracks(tracks...).
					Gap(8).
					Padding(8, 4, 8, leftPad).
					AlignItems(ui.Center).
					Children(func() {
						for ci, col := range cols {
							rc := resolved[rowOrigIdx][ci]
							fmtKind := strings.ToLower(strings.TrimSpace(col.Format))
							align := ui.Start
							if colNumeric[ci] {
								align = ui.End
							}
							ui.Row(c).FillWidth().MinWidth(0).Justify(align).AlignItems(ui.Center).Children(func() {
								switch {
								case rc.badge != nil:
									renderDeepBadge(c, rc.badge, env, colors)
								case fmtKind == "badge" && rc.text != "":
									renderDeepBadgeParts(c, rc.text, "", colors)
								case fmtKind == "bar" && rc.hasNum:
									ratio := float32(0)
									if colBarMax[ci] > 0 {
										ratio = float32(max(0, min(1, rc.num/colBarMax[ci])))
									}
									ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
										ui.Box(c).Grow(1).Height(6).Radius(3).Background(colors.Surface2).Clip().Children(func() {
											if ratio > 0 {
												ui.Box(c).FillHeight().WidthPercent(ratio * 100).Radius(3).Background(colors.Accent)
											}
										})
										ui.Text(c, rc.text).FontSize(11.5).TextColor(colors.Text2).FontFeatures("tnum").NoWrap()
									})
								case fmtKind == "sparkline" && len(rc.spark) >= 2:
									vals := rc.spark
									ui.Box(c).Size(56, 18).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
										drawMiniSparkline(p, r, vals, colors.Accent)
									})
								default:
									fg := colors.Text
									if rc.unknown {
										fg = colors.Text3
									}
									txt := ui.Text(c, rc.text).
										FontSize(12.5).
										LineHeight(1.35).
										TextColor(fg).
										FontFeatures("tnum")
									if colNumeric[ci] {
										txt.NoWrap()
									}
								}
							})
						}
					})
			})
			if rowBtn.Clicked() {
				if isSel {
					delete(st.selectedRows, tableKey)
					delete(st.selectedRowRefs, tableKey)
				} else {
					st.selectedRows[tableKey] = rowOrigIdx
					cellsMap := make(map[string]string, len(cols))
					parts := make([]string, 0, len(cols))
					for ci, col := range cols {
						key := strings.TrimSpace(col.Key)
						if key == "" {
							key = fmt.Sprintf("c%d", ci)
						}
						lbl := strings.TrimSpace(col.Label)
						if lbl == "" {
							lbl = key
						}
						txt := resolved[rowOrigIdx][ci].text
						cellsMap[key] = txt
						parts = append(parts, fmt.Sprintf("%s=%s", lbl, txt))
					}
					rowID := fmt.Sprintf("row-%d", rowOrigIdx)
					if len(cols) > 0 && !resolved[rowOrigIdx][0].unknown && strings.TrimSpace(resolved[rowOrigIdx][0].text) != "" {
						rowID = strings.TrimSpace(resolved[rowOrigIdx][0].text)
					}
					var srcCopy *model.GeneratedViewSourceKey
					if st.sourceKey != nil {
						cp := *st.sourceKey
						srcCopy = &cp
					}
					st.selectedRowRefs[tableKey] = DeepViewRowRef{
						CardKey:   st.cardKey,
						SourceKey: srcCopy,
						TableID:   tableKey,
						RowIndex:  rowOrigIdx,
						RowID:     rowID,
						Summary:   strings.Join(parts, " · "),
						Cells:     cellsMap,
					}
				}
			}
		}

		if selRef, ok := st.selectedRowRefs[tableKey]; ok {
			refCopy := selRef
			ui.Row(c.Key(pathKey+"-row-ref-bar")).
				FillWidth().
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(8).
				Margin(6, 0, 0, 0).
				Padding(6, 8).
				Radius(8).
				Background(colors.Canvas).
				Children(func() {
					ui.Text(c, "已选中："+refCopy.RowID).
						FontSize(11.5).
						TextColor(colors.Text2).
						Grow(1).
						MinWidth(0).
						MaxLines(1).
						Ellipsis("…")
					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						if onProposeDraft != nil {
							if uiButton(c, pathKey+"-quote-row", "引用到草稿", nil, btnGhost, colors, actionsDisabled).Clicked() && !actionsDisabled {
								onProposeDraft(DeepViewDraftProposal{
									Text:        refCopy.FormatDraftQuote(),
									SourceLabel: "表格行引用",
									CardKey:     st.cardKey,
									Kind:        "row_ref",
								})
							}
						}
						if uiButton(c, pathKey+"-clear-row", "取消选择", nil, btnGhost, colors, false).Clicked() {
							delete(st.selectedRows, tableKey)
							delete(st.selectedRowRefs, tableKey)
						}
					})
				})
		}

		if caption != "" {
			ui.Text(c, caption).FontSize(11.5).TextColor(colors.Text3).Margin(6, 0, 0, 0)
		}
	})
}

// --- Interactive controls ---

func renderDeepSlider(c *ui.Context, st *deepViewCardState, node *deepui.Node, env deepui.Env, pathKey, relPath string, colors palette) {
	minVal := resolveFloat(node.Min, env, 0)
	maxVal := resolveFloat(node.Max, env, 100)
	if maxVal <= minVal {
		maxVal = minVal + 1
	}
	stepVal := resolveFloat(node.Step, env, 0)

	cur := resolveFloat(node.Value, env, minVal)
	if node.ID != "" {
		if v, ok := st.values[node.ID]; ok && v.Kind == deepui.ValNumber {
			cur = v.Num
		}
	}
	cur = max(minVal, min(maxVal, cur))

	ptrKey := node.ID
	if ptrKey == "" {
		ptrKey = "anon:" + relPath
	}
	ptr := st.sliders[ptrKey]
	if ptr == nil {
		v := cur
		ptr = &v
		st.sliders[ptrKey] = ptr
	} else if node.ID != "" {
		*ptr = cur
	}

	valText := formatGroupedFloat(*ptr)
	if node.Unit != "" {
		valText += " " + node.Unit
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, node.Label).FontSize(12).TextColor(colors.Text2).NoWrap()
			ui.Text(c, valText).FontSize(12).FontWeight(600).TextColor(colors.Text).FontFeatures("tnum").NoWrap()
		})

		ui.Row(c).FillWidth().Height(32).AlignItems(ui.Center).Children(func() {
			sl := ui.SliderBase(c.Key(pathKey+"-sl"), ptr, minVal, maxVal).
				FillWidth().
				Height(18).
				PaddingX(8).
				Cursor(ui.CursorPointer)
			if node.Label != "" {
				sl.Label(node.Label)
			}
			if stepVal > 0 {
				sl.Step(stepVal)
			}

			frac := float32((*ptr - minVal) / (maxVal - minVal))
			frac = max(0, min(1, frac))
			sl.Draw(func(p *ui.Painter, r ui.Rect) {
				trackX := r.X + 8
				trackW := max(1, r.W-16)
				trackY := r.Y + (r.H-4)/2
				p.Fill(ui.Rect{X: trackX, Y: trackY, W: trackW, H: 4}, colors.Surface2, 2)
				if frac > 0 {
					p.Fill(ui.Rect{X: trackX, Y: trackY, W: trackW * frac, H: 4}, colors.Accent, 2)
				}
				kx := trackX + trackW*frac
				knob := ui.Rect{X: kx - 8, Y: r.Y + (r.H-16)/2, W: 16, H: 16}
				if !colors.Dark {
					p.Shadow(knob, 8, 0, 1, 3, 0, ui.Hex("#2B2127").Alpha(0.14))
				}
				p.Fill(knob, colors.Surface, 8)
				p.Stroke(knob, colors.Accent, 8, 1.5)
			})

			if sl.Changed() || (node.ID != "" && *ptr != cur) {
				next := *ptr
				if stepVal > 0 {
					next = minVal + math.Round((next-minVal)/stepVal)*stepVal
					next = max(minVal, min(maxVal, next))
					*ptr = next
				}
				if node.ID != "" {
					st.recordUserEdit(node.ID, deepui.NumberValue(next))
				}
			}
		})
	})
}

func renderDeepNumber(c *ui.Context, st *deepViewCardState, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	hasMin := node.Min.IsSet()
	hasMax := node.Max.IsSet()
	minVal := resolveFloat(node.Min, env, -math.MaxFloat64)
	maxVal := resolveFloat(node.Max, env, math.MaxFloat64)
	stepVal := resolveFloat(node.Step, env, 1)
	if stepVal <= 0 {
		stepVal = 1
	}

	cur := resolveFloat(node.Value, env, 0)
	if v, ok := st.values[node.ID]; ok && v.Kind == deepui.ValNumber {
		cur = v.Num
	}

	clampNum := func(x float64) float64 {
		if hasMin && x < minVal {
			x = minVal
		}
		if hasMax && x > maxVal {
			x = maxVal
		}
		return x
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		if node.Label != "" {
			ui.Text(c, node.Label).FontSize(12).TextColor(colors.Text2).NoWrap()
		}
		ui.Row(c).
			FillWidth().
			Height(32).
			Padding(0, 4, 0, 10).
			Radius(8).
			Background(colors.Surface).
			Border(1, colors.LineStrong).
			AlignItems(ui.Center).
			Gap(4).
			Children(func() {
				ui.Text(c, formatGroupedFloat(cur)).
					FontSize(13).
					TextColor(colors.Text).
					FontFeatures("tnum").
					NoWrap()
				ui.Spacer(c)
				if node.Unit != "" {
					ui.Text(c, node.Unit).
						FontSize(12).
						TextColor(colors.Text3).
						Margin(0, 2, 0, 0).
						NoWrap()
				}

				decDisabled := hasMin && cur <= minVal
				incDisabled := hasMax && cur >= maxVal
				decLbl := "减少"
				incLbl := "增加"
				if node.Label != "" {
					decLbl = node.Label + " 减少"
					incLbl = node.Label + " 增加"
				}

				decBtn := ui.ButtonBase(c.Key(pathKey + "-dec")).
					Size(22, 22).
					Radius(5).
					Center().
					Label(decLbl).
					Cursor(ui.CursorPointer).
					Disabled(decDisabled).
					Transition(uiColorTransition)
				if !decDisabled && (decBtn.Hovered() || decBtn.Pressed()) {
					decBtn.Background(colors.Hover)
				}
				decBtn.Children(func() {
					ui.Icon(c, iconMinus).FontSize(12).TextColor(colors.Text2)
				})
				if decBtn.Clicked() && !decDisabled && node.ID != "" {
					st.recordUserEdit(node.ID, deepui.NumberValue(clampNum(cur-stepVal)))
				}

				incBtn := ui.ButtonBase(c.Key(pathKey + "-inc")).
					Size(22, 22).
					Radius(5).
					Center().
					Label(incLbl).
					Cursor(ui.CursorPointer).
					Disabled(incDisabled).
					Transition(uiColorTransition)
				if !incDisabled && (incBtn.Hovered() || incBtn.Pressed()) {
					incBtn.Background(colors.Hover)
				}
				incBtn.Children(func() {
					ui.Icon(c, iconPlus).FontSize(12).TextColor(colors.Text2)
				})
				if incBtn.Clicked() && !incDisabled && node.ID != "" {
					st.recordUserEdit(node.ID, deepui.NumberValue(clampNum(cur+stepVal)))
				}
			})
	})
}

func renderDeepChoice(c *ui.Context, st *deepViewCardState, node *deepui.Node, env deepui.Env, pathKey string, colors palette) {
	cur := st.values[node.ID]

	isSelected := func(opt deepui.Option) bool {
		ov := opt.ChoiceValue()
		if node.Multi {
			if cur.Kind != deepui.ValList {
				return false
			}
			for _, item := range cur.List {
				if deepValEqual(item, ov) {
					return true
				}
			}
			return false
		}
		return deepValEqual(cur, ov)
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		if node.Label != "" {
			ui.Text(c, node.Label).FontSize(12).TextColor(colors.Text2)
		}
		ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
			for i, opt := range node.Options {
				o := opt
				sel := isSelected(o)
				btn := ui.ButtonBase(c.Key(fmt.Sprintf("%s/c%d", pathKey, i))).
					Height(28).
					PaddingX(11).
					Radius(8).
					Center().
					Cursor(ui.CursorPointer).
					Transition(uiColorTransition)

				bg, border, fg := colors.Surface, colors.LineStrong, colors.Text
				weight := 400
				switch {
				case sel:
					bg, border, fg = colors.AccentSoft, colors.Accent, colors.Accent
					weight = 500
				case btn.Hovered() || btn.Pressed():
					border, fg = colors.Accent, colors.Accent
				}
				btn.Background(bg).Border(1, border).Children(func() {
					ui.Text(c, o.Label).FontSize(12.5).FontWeight(weight).TextColor(fg).NoWrap()
				})
				if btn.Clicked() && node.ID != "" {
					ov := o.ChoiceValue()
					if node.Multi {
						var next []deepui.Value
						found := false
						if cur.Kind == deepui.ValList {
							for _, item := range cur.List {
								if deepValEqual(item, ov) {
									found = true
									continue
								}
								next = append(next, item)
							}
						}
						if !found {
							next = append(next, ov)
						}
						st.recordUserEdit(node.ID, deepui.ListValue(next...))
					} else {
						st.recordUserEdit(node.ID, ov)
					}
				}
			}
		})
	})
}

func renderDeepToggle(c *ui.Context, st *deepViewCardState, node *deepui.Node, env deepui.Env, pathKey, relPath string, colors palette) {
	cur := false
	if node.ID != "" {
		if v, ok := st.values[node.ID]; ok && v.Kind == deepui.ValBool {
			cur = v.Bool
		} else if node.Value.IsSet() {
			rv, _ := node.Value.Resolve(env)
			cur = rv.Kind == deepui.ValBool && rv.Bool
		}
	} else if node.Value.IsSet() {
		rv, _ := node.Value.Resolve(env)
		cur = rv.Kind == deepui.ValBool && rv.Bool
	}

	ptrKey := node.ID
	if ptrKey == "" {
		ptrKey = "anon:" + relPath
	}
	ptr := st.toggles[ptrKey]
	if ptr == nil {
		v := cur
		ptr = &v
		st.toggles[ptrKey] = ptr
	} else if node.ID != "" {
		*ptr = cur
	}

	ui.Row(c.Key(pathKey)).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(10).
		Children(func() {
			if node.Label != "" {
				lblBtn := ui.ButtonBase(c.Key(pathKey + "-lbl")).
					Grow(1).
					MinWidth(0).
					AlignItems(ui.Center).
					Justify(ui.Start).
					Cursor(ui.CursorPointer)
				lblBtn.Children(func() {
					ui.Text(c, node.Label).FontSize(12.5).TextColor(colors.Text)
				})
				if lblBtn.Clicked() {
					*ptr = !*ptr
					if node.ID != "" {
						st.recordUserEdit(node.ID, deepui.BoolValue(*ptr))
					}
				}
			}
			sw := ui.Switch(c.Key(pathKey+"-sw"), ptr).Cursor(ui.CursorPointer)
			if node.Label != "" {
				sw.Label(node.Label + " 开关")
			}
			if sw.Changed() || (node.ID != "" && *ptr != cur) {
				if node.ID != "" {
					st.recordUserEdit(node.ID, deepui.BoolValue(*ptr))
				}
			}
		})
}

func renderDeepInput(c *ui.Context, st *deepViewCardState, node *deepui.Node, env deepui.Env, pathKey, relPath string, colors palette) {
	cur := ""
	if node.ID != "" {
		if v, ok := st.values[node.ID]; ok {
			cur = v.String()
		} else if node.Value.IsSet() {
			cur = resolveString(node.Value, env)
		}
	} else if node.Value.IsSet() {
		cur = resolveString(node.Value, env)
	}

	ptrKey := node.ID
	if ptrKey == "" {
		ptrKey = "anon:" + relPath
	}
	ptr := st.inputs[ptrKey]
	if ptr == nil {
		v := cur
		ptr = &v
		st.inputs[ptrKey] = ptr
	} else if node.ID != "" {
		*ptr = cur
	}

	ui.Column(c.Key(pathKey)).FillWidth().Gap(6).Children(func() {
		if node.Label != "" {
			ui.Text(c, node.Label).FontSize(12).TextColor(colors.Text2)
		}
		border := colors.LineStrong
		if node.Multiline {
			box := ui.Column(c.Key(pathKey + "-ta-box")).
				FillWidth().
				Padding(8, 10).
				Radius(9).
				Background(colors.Surface).
				Transition(uiColorTransition)
			box.Children(func() {
				ta := ui.TextAreaBase(c.Key(pathKey+"-ta"), ptr).
					FillWidth().
					MinHeight(56).
					MaxHeight(120).
					Placeholder(node.PlaceholderText).
					FontSize(12.5).
					LineHeight(1.5).
					TextColor(colors.Text).
					ReadOnly(node.ReadOnly)
				if node.Label != "" {
					ta.Label(node.Label)
				}
				if ta.Focused() {
					border = colors.Accent
				}
			})
			box.Border(1, border)
		} else {
			row := ui.Row(c.Key(pathKey + "-in-box")).
				FillWidth().
				Height(32).
				PaddingX(10).
				AlignItems(ui.Center).
				Background(colors.Surface).
				Radius(8).
				Transition(uiColorTransition)
			row.Children(func() {
				in := ui.TextInputBase(c.Key(pathKey+"-in"), ptr).
					Grow(1).
					Placeholder(node.PlaceholderText).
					FontSize(12.5).
					TextColor(colors.Text).
					ReadOnly(node.ReadOnly)
				if node.Label != "" {
					in.Label(node.Label)
				}
				if in.Focused() {
					border = colors.Accent
				}
			})
			row.Border(1, border)
		}

		if node.MaxLength > 0 && utf8.RuneCountInString(*ptr) > node.MaxLength {
			runes := []rune(*ptr)
			*ptr = string(runes[:node.MaxLength])
		}
		if node.ID != "" && *ptr != cur {
			st.recordUserEdit(node.ID, deepui.StringValue(*ptr))
		}
	})
}

func renderDeepOptions(c *ui.Context, st *deepViewCardState, node *deepui.Node, pathKey string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	if len(node.Options) == 0 {
		return
	}
	ui.Row(c.Key(pathKey)).FillWidth().Wrap().Gap(6).Children(func() {
		for i, opt := range node.Options {
			o := opt
			btn := ui.ButtonBase(c.Key(fmt.Sprintf("%s/opt%d", pathKey, i))).
				Height(30).
				PaddingX(12).
				Radius(8).
				Center().
				Cursor(ui.CursorPointer).
				Disabled(actionsDisabled).
				Transition(uiColorTransition)
			if o.Description != "" {
				btn.Tooltip(o.Description)
			} else if actionsDisabled {
				btn.Tooltip("生成完成后可选择")
			}
			border := colors.LineStrong
			fg := colors.Text
			if actionsDisabled {
				border = colors.Line
				fg = colors.Text3
			} else if btn.Hovered() || btn.Pressed() {
				border = colors.Accent
				fg = colors.Accent
			}
			btn.Background(colors.Surface).Border(1, border).Children(func() {
				ui.Text(c, o.Label).FontSize(12.5).TextColor(fg).NoWrap()
			})
			if !actionsDisabled && btn.Clicked() && onProposeDraft != nil {
				draft := strings.TrimSpace(o.Label)
				if draft == "" {
					draft = strings.TrimSpace(o.Description)
				}
				if draft != "" {
					onProposeDraft(DeepViewDraftProposal{
						Text:        draft,
						SourceLabel: "卡片选项",
						CardKey:     st.cardKey,
						Kind:        "option",
					})
				}
			}
		}
	})
}

func renderDeepSubmit(c *ui.Context, st *deepViewCardState, doc *deepui.Doc, node *deepui.Node, env deepui.Env, pathKey string, actionsDisabled bool, colors palette, onProposeDraft func(DeepViewDraftProposal)) {
	label := strings.TrimSpace(node.Label)
	if label == "" {
		label = "填入输入框"
	}
	ui.Row(c.Key(pathKey)).FillWidth().Justify(ui.End).Children(func() {
		if uiButton(c, pathKey+"-btn", label, nil, btnPrimary, colors, actionsDisabled).Clicked() && !actionsDisabled && onProposeDraft != nil {
			summary := formatDeepViewSummary(doc, env)
			if summary == "" {
				summary = label
			}
			onProposeDraft(DeepViewDraftProposal{
				Text:        summary,
				SourceLabel: "表单汇总",
				CardKey:     st.cardKey,
				Kind:        "submit",
			})
		}
	})
}

// --- Placeholders & unsupported ---

func renderDeepPlaceholder(c *ui.Context, node *deepui.Node, pathKey string, colors palette) {
	shape := deepui.ShapeBlock
	if node.Placeholder != nil {
		shape = node.Placeholder.Shape()
	}
	switch shape {
	case deepui.ShapeMetric:
		ui.Column(c.Key(pathKey)).FillWidth().Height(60).Radius(9).Background(colors.Canvas).Padding(8, 10).Gap(6).Children(func() {
			ui.Box(c).WidthPercent(42).Height(10).Radius(4).Background(colors.Surface2)
			ui.Box(c).WidthPercent(68).Height(20).Radius(5).Background(colors.Surface2)
		})
	case deepui.ShapeRows:
		ui.Column(c.Key(pathKey)).FillWidth().Gap(8).Padding(4, 0).Children(func() {
			ui.Box(c).FillWidth().Height(14).Radius(4).Background(colors.Surface2)
			ui.Box(c).FillWidth().Height(22).Radius(5).Background(colors.Canvas)
			ui.Box(c).FillWidth().Height(22).Radius(5).Background(colors.Canvas)
			ui.Box(c).WidthPercent(80).Height(22).Radius(5).Background(colors.Canvas)
		})
	case deepui.ShapeChart:
		ui.Box(c.Key(pathKey)).FillWidth().Height(120).Radius(9).Background(colors.Canvas).Padding(12).Children(func() {
			ui.Row(c).Fill().AlignItems(ui.End).Gap(10).Children(func() {
				ui.Box(c).Grow(1).HeightPercent(72).Radius(4).Background(colors.Surface2)
				ui.Box(c).Grow(1).HeightPercent(45).Radius(4).Background(colors.Surface2)
				ui.Box(c).Grow(1).HeightPercent(58).Radius(4).Background(colors.Surface2)
				ui.Box(c).Grow(1).HeightPercent(30).Radius(4).Background(colors.Surface2)
			})
		})
	default:
		ui.Box(c.Key(pathKey)).FillWidth().Height(36).Radius(8).Background(colors.Surface2)
	}
}

func renderDeepUnsupported(c *ui.Context, node *deepui.Node, pathKey string, colors palette) {
	notice := "暂不支持数学坐标系交互，原始数据如下"
	if node.Type == deepui.TypeMap {
		notice = "暂不支持地图交互，原始数据如下"
	}
	ui.Column(c.Key(pathKey)).
		FillWidth().
		Background(colors.Canvas).
		Border(1, colors.Line).
		Radius(9).
		Padding(10).
		Gap(6).
		Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Icon(c, iconInfo).FontSize(13).TextColor(colors.Text3)
				ui.Text(c, notice).FontSize(12).TextColor(colors.Text2)
			})
			if len(node.Raw) > 0 {
				ui.Text(c, formatRawSummary(node.Raw)).
					Font(fontMono).
					FontSize(11).
					LineHeight(1.45).
					TextColor(colors.Text3)
			}
		})
}

// --- Markdown export & draft summary ---

// deepViewMarkdownTable formats all Table and Chart nodes in doc as GFM
// Markdown tables using the current evaluated env.
func deepViewMarkdownTable(doc *deepui.Doc, env deepui.Env) string {
	if doc == nil || doc.Root == nil {
		return ""
	}
	var blocks []string
	var walk func(n *deepui.Node)
	walk = func(n *deepui.Node) {
		if n == nil {
			return
		}
		switch n.Type {
		case deepui.TypeStack, deepui.TypeRow, deepui.TypeTabs:
			for _, ch := range n.Children {
				walk(ch)
			}
		case deepui.TypeTable:
			if md := formatTableMarkdown(n, env); md != "" {
				blocks = append(blocks, md)
			}
		case deepui.TypeChart:
			if md := formatChartMarkdown(n, env); md != "" {
				blocks = append(blocks, md)
			}
		}
	}
	walk(doc.Root)
	return strings.Join(blocks, "\n\n")
}

func formatTableMarkdown(node *deepui.Node, env deepui.Env) string {
	if len(node.Columns) == 0 {
		return ""
	}
	var b strings.Builder
	headers := make([]string, len(node.Columns))
	seps := make([]string, len(node.Columns))
	for i, col := range node.Columns {
		lbl := col.Label
		if lbl == "" {
			lbl = col.Key
		}
		headers[i] = escapeMDCell(lbl)
		seps[i] = "---"
	}
	b.WriteString("| " + strings.Join(headers, " | ") + " |\n")
	b.WriteString("| " + strings.Join(seps, " | ") + " |")
	for _, row := range node.Rows {
		cells := make([]string, len(node.Columns))
		for i, col := range node.Columns {
			if i >= len(row) {
				continue
			}
			cell := row[i]
			if cell.Badge != nil {
				cells[i] = escapeMDCell(resolveString(cell.Badge.Text, env))
			} else {
				v, _ := cell.Value.Resolve(env)
				cells[i] = escapeMDCell(formatTableCell(v, col))
			}
		}
		b.WriteString("\n| " + strings.Join(cells, " | ") + " |")
	}
	return b.String()
}

func formatChartMarkdown(node *deepui.Node, env deepui.Env) string {
	if len(node.Data) > 0 && node.XKey != "" && node.YKey != "" {
		keys := []string{node.XKey, node.YKey}
		if node.ColorKey != "" {
			keys = append(keys, node.ColorKey)
		}
		var b strings.Builder
		headers := make([]string, len(keys))
		seps := make([]string, len(keys))
		for i, k := range keys {
			headers[i] = escapeMDCell(k)
			seps[i] = "---"
		}
		b.WriteString("| " + strings.Join(headers, " | ") + " |\n")
		b.WriteString("| " + strings.Join(seps, " | ") + " |")
		for _, row := range node.Data {
			cells := make([]string, len(keys))
			for i, k := range keys {
				cells[i] = escapeMDCell(row[k].String())
			}
			b.WriteString("\n| " + strings.Join(cells, " | ") + " |")
		}
		return b.String()
	}

	if len(node.Series) == 0 {
		return ""
	}
	nRows := len(node.Categories)
	for _, s := range node.Series {
		if len(s.Values) > nRows {
			nRows = len(s.Values)
		}
	}
	if nRows == 0 {
		return ""
	}

	headers := make([]string, 0, len(node.Series)+1)
	seps := make([]string, 0, len(node.Series)+1)
	headers = append(headers, "项目")
	seps = append(seps, "---")
	for i, s := range node.Series {
		name := s.Name
		if name == "" {
			name = fmt.Sprintf("系列 %d", i+1)
		}
		if node.Unit != "" {
			name = fmt.Sprintf("%s (%s)", name, node.Unit)
		}
		headers = append(headers, escapeMDCell(name))
		seps = append(seps, "---")
	}

	var b strings.Builder
	b.WriteString("| " + strings.Join(headers, " | ") + " |\n")
	b.WriteString("| " + strings.Join(seps, " | ") + " |")
	for r := 0; r < nRows; r++ {
		cells := make([]string, 0, len(node.Series)+1)
		cat := fmt.Sprintf("#%d", r+1)
		if r < len(node.Categories) {
			cat = node.Categories[r].String()
		}
		cells = append(cells, escapeMDCell(cat))
		for _, s := range node.Series {
			valStr := ""
			if r < len(s.Values) {
				v, _ := s.Values[r].Resolve(env)
				valStr = formatDisplayValue(v)
			}
			cells = append(cells, escapeMDCell(valStr))
		}
		b.WriteString("\n| " + strings.Join(cells, " | ") + " |")
	}
	return b.String()
}

func formatDeepViewSummary(doc *deepui.Doc, env deepui.Env) string {
	if doc == nil || doc.Root == nil {
		return ""
	}
	var lines []string
	var walk func(n *deepui.Node)
	walk = func(n *deepui.Node) {
		if n == nil {
			return
		}
		switch n.Type {
		case deepui.TypeStack, deepui.TypeRow, deepui.TypeTabs:
			for _, ch := range n.Children {
				walk(ch)
			}
		case deepui.TypeSlider, deepui.TypeNumber, deepui.TypeChoice, deepui.TypeToggle, deepui.TypeInput:
			if n.ID == "" {
				return
			}
			v, ok := env.Values[n.ID]
			if !ok {
				return
			}
			label := n.Label
			if label == "" {
				label = n.ID
			}
			valStr := formatDisplayValue(v)
			if n.Type == deepui.TypeToggle {
				if v.Kind == deepui.ValBool && v.Bool {
					valStr = "开启"
				} else {
					valStr = "关闭"
				}
			} else if n.Type == deepui.TypeChoice {
				valStr = formatChoiceDisplay(n, v)
			}
			if n.Unit != "" && valStr != "" {
				valStr += " " + n.Unit
			}
			lines = append(lines, fmt.Sprintf("%s：%s", label, valStr))
		}
	}
	walk(doc.Root)
	return strings.Join(lines, "\n")
}

func formatChoiceDisplay(node *deepui.Node, v deepui.Value) string {
	labelFor := func(item deepui.Value) string {
		for _, opt := range node.Options {
			if deepValEqual(opt.ChoiceValue(), item) {
				return opt.Label
			}
		}
		return item.String()
	}
	if v.Kind == deepui.ValList {
		parts := make([]string, len(v.List))
		for i, item := range v.List {
			parts[i] = labelFor(item)
		}
		return strings.Join(parts, "、")
	}
	return labelFor(v)
}

// --- Helpers ---

func docHasTabularOrChart(n *deepui.Node) bool {
	if n == nil {
		return false
	}
	if n.Type == deepui.TypeTable || n.Type == deepui.TypeChart {
		return true
	}
	for _, ch := range n.Children {
		if docHasTabularOrChart(ch) {
			return true
		}
	}
	return false
}

func resolveString(p deepui.Prop, env deepui.Env) string {
	if !p.IsSet() {
		return ""
	}
	v, err := p.Resolve(env)
	if err != nil {
		return ""
	}
	return v.String()
}

func resolveFloat(p deepui.Prop, env deepui.Env, fallback float64) float64 {
	if !p.IsSet() {
		return fallback
	}
	v, err := p.Resolve(env)
	if err != nil {
		return fallback
	}
	switch v.Kind {
	case deepui.ValNumber:
		if math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return fallback
		}
		return v.Num
	case deepui.ValString:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v.Str), 64); err == nil {
			return f
		}
	}
	return fallback
}

func formatDisplayValue(v deepui.Value) string {
	if v.Kind == deepui.ValNumber {
		return formatGroupedFloat(v.Num)
	}
	return v.String()
}

func formatGroupedFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return deepui.NumberValue(f).String()
	}
	clean, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 10, 64), 64)
	if clean == 0 {
		clean = 0 // avoid -0
	}
	neg := clean < 0
	absVal := math.Abs(clean)
	s := strconv.FormatFloat(absVal, 'f', -1, 64)
	whole, frac, hasFrac := strings.Cut(s, ".")
	if len(whole) >= 4 {
		var b strings.Builder
		for i, ch := range whole {
			if i > 0 && (len(whole)-i)%3 == 0 {
				b.WriteByte(',')
			}
			b.WriteRune(ch)
		}
		whole = b.String()
	}
	out := whole
	if hasFrac && frac != "" {
		out += "." + frac
	}
	if neg {
		return "-" + out
	}
	return out
}

func formatTableCell(v deepui.Value, col deepui.Column) string {
	fmtKind := strings.ToLower(strings.TrimSpace(col.Format))
	switch fmtKind {
	case "currency":
		if v.Kind == deepui.ValNumber {
			sym := currencySymbol(col.Currency)
			if v.Num < 0 {
				return "-" + sym + formatGroupedFloat(-v.Num)
			}
			return sym + formatGroupedFloat(v.Num)
		}
	case "percent":
		if v.Kind == deepui.ValNumber {
			n := v.Num
			if math.Abs(n) <= 1 && n != 0 && math.Trunc(n) != n {
				n *= 100
			}
			return formatGroupedFloat(n) + "%"
		}
	case "number":
		if v.Kind == deepui.ValNumber {
			return formatGroupedFloat(v.Num)
		}
	}
	return formatDisplayValue(v)
}

func currencySymbol(code string) string {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "", "CNY", "RMB", "¥":
		return "¥"
	case "USD", "$":
		return "$"
	case "EUR", "€":
		return "€"
	case "GBP", "£":
		return "£"
	case "JPY":
		return "¥"
	default:
		return code + " "
	}
}

func deepValEqual(a, b deepui.Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case deepui.ValNull:
		return true
	case deepui.ValNumber:
		return a.Num == b.Num
	case deepui.ValString:
		return a.Str == b.Str
	case deepui.ValBool:
		return a.Bool == b.Bool
	}
	return false
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func extractDomain(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(u.Host, "www.")
}

func isSafeExternalURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func formatRawSummary(raw map[string]any) string {
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		lines = append(lines, fmt.Sprintf("%s: %v", k, raw[k]))
	}
	out := strings.Join(lines, "\n")
	if utf8.RuneCountInString(out) > 280 {
		r := []rune(out)
		out = string(r[:280]) + "…"
	}
	return out
}
