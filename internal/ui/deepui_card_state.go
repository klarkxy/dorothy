package ui

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

const (
	defaultMaxDeepViewCards = 128
	maxDeepViewKeySegment   = 96
)

// DeepViewCardScope carries host-assigned provenance and lifecycle state for
// rendering one DeepUI card block inside a streaming turn or finalized history
// message (GV-02, D167).
type DeepViewCardScope struct {
	WorkspaceID   string
	SegmentID     string
	TurnID        string
	MessageID     string
	BlockIndex    int
	BlockID       string
	SchemaVersion int
	Streaming     bool
	FenceOpen     bool
	Aborted       bool
}

// CanonicalCardKey returns the collision-free GV-01 canonical key for this scope.
// Returns "" when neither a valid StreamKey nor SourceKey can be constructed
// (callers then fall back to an explicit legacy cardKey).
func (sc DeepViewCardScope) CanonicalCardKey() string {
	if sk, ok := sc.StreamKey(); ok {
		return sk.CanonicalKey()
	}
	if src, ok := sc.SourceKey(); ok {
		return src.CanonicalKey()
	}
	return ""
}

// StreamKey builds the provisional streaming key when Streaming is true and a
// TurnID is present.
func (sc DeepViewCardScope) StreamKey() (model.GeneratedViewStreamKey, bool) {
	if !sc.Streaming || strings.TrimSpace(sc.TurnID) == "" {
		return model.GeneratedViewStreamKey{}, false
	}
	idx := sc.BlockIndex
	if idx < 0 {
		idx = 0
	}
	sk := model.GeneratedViewStreamKey{
		WorkspaceID: normalizeDeepViewKeyPart(sc.WorkspaceID, "default"),
		SegmentID:   normalizeDeepViewKeyPart(sc.SegmentID, "default"),
		TurnID:      normalizeDeepViewKeyPart(sc.TurnID, "turn"),
		BlockIndex:  idx,
	}
	if sk.Validate() != nil {
		return model.GeneratedViewStreamKey{}, false
	}
	return sk, true
}

// SourceKey builds the finalized message block source key when Streaming is
// false and MessageID is present.
func (sc DeepViewCardScope) SourceKey() (model.GeneratedViewSourceKey, bool) {
	if sc.Streaming || strings.TrimSpace(sc.MessageID) == "" {
		return model.GeneratedViewSourceKey{}, false
	}
	blockID := strings.TrimSpace(sc.BlockID)
	if blockID == "" {
		idx := sc.BlockIndex
		if idx < 0 {
			idx = 0
		}
		blockID = fmt.Sprintf("dv-%d", idx)
	}
	src := model.GeneratedViewSourceKey{
		WorkspaceID: normalizeDeepViewKeyPart(sc.WorkspaceID, "default"),
		SegmentID:   normalizeDeepViewKeyPart(sc.SegmentID, "default"),
		MessageID:   normalizeDeepViewKeyPart(sc.MessageID, "msg"),
		BlockID:     normalizeDeepViewKeyPart(blockID, "dv-0"),
	}
	if src.Validate() != nil {
		return model.GeneratedViewSourceKey{}, false
	}
	return src, true
}

// normalizeDeepViewKeyPart produces a deterministic GV-01-safe key component
// (trimmed, no control chars, <= maxDeepViewKeySegment bytes). Paths or long
// IDs are hashed with a readable prefix so workspace paths on Windows never
// fail GeneratedViewSourceKey.Validate().
func normalizeDeepViewKeyPart(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	var cleaned strings.Builder
	cleaned.Grow(len(s))
	for _, r := range s {
		if r == 0 || unicode.IsControl(r) {
			continue
		}
		cleaned.WriteRune(r)
	}
	s = strings.TrimSpace(cleaned.String())
	if s == "" {
		return fallback
	}
	if len(s) <= maxDeepViewKeySegment {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	hashHex := hex.EncodeToString(sum[:8])
	prefix := s
	if len(prefix) > 48 {
		// Trim safely on a UTF-8 rune boundary.
		for len(prefix) > 48 {
			_, size := utf8.DecodeLastRuneInString(prefix)
			if size <= 0 {
				break
			}
			prefix = prefix[:len(prefix)-size]
		}
		prefix = strings.TrimSpace(prefix)
	}
	if prefix == "" {
		return fallback + "-" + hashHex
	}
	return prefix + "-" + hashHex
}

// parseDeepUIFenceInfo inspects a Markdown fenced code block info string and
// returns (schemaVersion, isDeepUI). schemaVersion == 0 means default version 1;
// schemaVersion < 0 indicates an unrecognized explicit version tag that must
// degrade locally. Mirrors internal/deepui/document.go.
func parseDeepUIFenceInfo(info string) (int, bool) {
	fields := strings.Fields(strings.TrimSpace(info))
	if len(fields) == 0 {
		return 0, false
	}
	head := strings.ToLower(fields[0])
	if head == "deepui" {
		ver := 0
		if len(fields) > 1 {
			ver = parseDeepUISchemaTag(fields[1])
		}
		return ver, true
	}
	if strings.HasPrefix(head, "deepui@") || strings.HasPrefix(head, "deepui:") {
		tag := head[len("deepui")+1:]
		return parseDeepUISchemaTag(tag), true
	}
	return 0, false
}

func parseDeepUISchemaTag(tag string) int {
	t := strings.TrimSpace(strings.ToLower(tag))
	t = strings.TrimPrefix(t, "v")
	t = strings.TrimPrefix(t, "schema=")
	t = strings.TrimPrefix(t, "version=")
	n, err := strconv.Atoi(t)
	if err != nil || n <= 0 {
		return -1
	}
	return n
}

// InvalidatedControlInput records one user-edited control value that became
// incompatible across a streaming update or presentation revision, preserving a
// recoverable draft while resetting the active control to its new valid default.
type InvalidatedControlInput struct {
	ControlID        string
	Label            string
	OldValue         deepui.Value
	Reason           string
	Message          string
	RecoverableDraft string
	Timestamp        time.Time
}

// DeepViewRowRef captures a client-local selected table row reference for
// quoting into the composer draft without mutating snapshots or waking a model.
type DeepViewRowRef struct {
	CardKey   string
	SourceKey *model.GeneratedViewSourceKey
	TableID   string
	RowIndex  int
	RowID     string
	Summary   string
	Cells     map[string]string
}

// FormatDraftQuote formats the selected row as a human-readable draft snippet.
func (r DeepViewRowRef) FormatDraftQuote() string {
	if strings.TrimSpace(r.Summary) != "" {
		return fmt.Sprintf("引用行（%s）：%s", r.RowID, r.Summary)
	}
	return fmt.Sprintf("引用行（%s）", r.RowID)
}

// DeepViewDraftProposal represents a card-initiated draft insertion waiting for
// owner confirmation when the composer already contains non-empty draft text.
type DeepViewDraftProposal struct {
	Text        string
	SourceLabel string
	CardKey     string
	Kind        string // "option", "submit", "row_ref", "recovery"
}

// cardControlInfo pairs a GV-01 ControlDescriptor with native rendering metadata
// (Unit and raw Options) so compatibility checks work identically for native
// cards and GV-01 restricted layouts.
type cardControlInfo struct {
	Desc    model.ControlDescriptor
	Unit    string
	Options []deepui.Option
}

// DeepViewCardSnapshot is a read-only inspection view of one card's local state
// used by tests and diagnostics.
type DeepViewCardSnapshot struct {
	CardKey         string
	WorkspaceID     string
	SegmentID       string
	TurnID          string
	GeneratedViewID string
	SnapshotID      string
	PresentationRev int64
	ObservedAt      time.Time
	SourceKey       *model.GeneratedViewSourceKey
	StreamKey       *model.GeneratedViewStreamKey
	Streaming       bool
	Aborted         bool
	Degraded        bool
	DegradeReason   string
	Dirty           bool
	Values          map[string]deepui.Value
	Edited          map[string]bool
	Invalidated     map[string]InvalidatedControlInput
	SelectedRows    map[string]DeepViewRowRef
	TableFilterCol  map[string]string
	TableFilterVal  map[string]string
	SortCol         map[string]int
	SortAsc         map[string]bool
	TabSelected     map[string]int
}

func newDeepViewCardState() *deepViewCardState {
	return &deepViewCardState{
		values:           map[string]deepui.Value{},
		edited:           map[string]bool{},
		controls:         map[string]cardControlInfo{},
		invalidated:      map[string]InvalidatedControlInput{},
		sliders:          map[string]*float64{},
		toggles:          map[string]*bool{},
		inputs:           map[string]*string{},
		tabSelected:      map[string]*int{},
		stepsExpanded:    map[string]bool{},
		sortCol:          map[string]int{},
		sortAsc:          map[string]bool{},
		tableFilterCol:   map[string]string{},
		tableFilterVal:   map[string]string{},
		tableFilterInput: map[string]*string{},
		tableFilterOpen:  map[string]bool{},
		selectedRows:     map[string]int{},
		selectedRowRefs:  map[string]DeepViewRowRef{},
	}
}

func (st *deepViewCardState) ensureMaps() {
	if st.values == nil {
		st.values = map[string]deepui.Value{}
	}
	if st.edited == nil {
		st.edited = map[string]bool{}
	}
	if st.controls == nil {
		st.controls = map[string]cardControlInfo{}
	}
	if st.invalidated == nil {
		st.invalidated = map[string]InvalidatedControlInput{}
	}
	if st.sliders == nil {
		st.sliders = map[string]*float64{}
	}
	if st.toggles == nil {
		st.toggles = map[string]*bool{}
	}
	if st.inputs == nil {
		st.inputs = map[string]*string{}
	}
	if st.tabSelected == nil {
		st.tabSelected = map[string]*int{}
	}
	if st.stepsExpanded == nil {
		st.stepsExpanded = map[string]bool{}
	}
	if st.sortCol == nil {
		st.sortCol = map[string]int{}
	}
	if st.sortAsc == nil {
		st.sortAsc = map[string]bool{}
	}
	if st.tableFilterCol == nil {
		st.tableFilterCol = map[string]string{}
	}
	if st.tableFilterVal == nil {
		st.tableFilterVal = map[string]string{}
	}
	if st.tableFilterInput == nil {
		st.tableFilterInput = map[string]*string{}
	}
	if st.tableFilterOpen == nil {
		st.tableFilterOpen = map[string]bool{}
	}
	if st.selectedRows == nil {
		st.selectedRows = map[string]int{}
	}
	if st.selectedRowRefs == nil {
		st.selectedRowRefs = map[string]DeepViewRowRef{}
	}
}

func (st *deepViewCardState) syncWidgetPointers(controlID string, v deepui.Value) {
	if ptr := st.sliders[controlID]; ptr != nil && v.Kind == deepui.ValNumber {
		*ptr = v.Num
	}
	if ptr := st.toggles[controlID]; ptr != nil && v.Kind == deepui.ValBool {
		*ptr = v.Bool
	}
	if ptr := st.inputs[controlID]; ptr != nil && v.Kind == deepui.ValString {
		*ptr = v.Str
	}
}

// recordUserEdit records a deliberate local user modification to controlID.
func (st *deepViewCardState) recordUserEdit(controlID string, v deepui.Value) {
	if st == nil || controlID == "" {
		return
	}
	st.ensureMaps()
	st.values[controlID] = v
	st.edited[controlID] = true
	st.dirty = true
	st.localStateVersion++
	delete(st.invalidated, controlID)
	st.syncWidgetPointers(controlID, v)
}

func (st *deepViewCardState) effectiveGeneratedViewID() string {
	if st == nil {
		return ""
	}
	if strings.TrimSpace(st.generatedViewID) != "" {
		return strings.TrimSpace(st.generatedViewID)
	}
	if st.resultSnapshot != nil && strings.TrimSpace(st.resultSnapshot.DefinitionID) != "" {
		return strings.TrimSpace(st.resultSnapshot.DefinitionID)
	}
	return deriveGeneratedViewID(st.cardKey, st.sourceKey)
}

func (st *deepViewCardState) effectiveSnapshotID() string {
	if st == nil {
		return ""
	}
	if st.resultSnapshot != nil && strings.TrimSpace(st.resultSnapshot.SnapshotID) != "" {
		return strings.TrimSpace(st.resultSnapshot.SnapshotID)
	}
	if strings.TrimSpace(st.snapshotID) != "" {
		return strings.TrimSpace(st.snapshotID)
	}
	return deriveStaticSnapshotID(st.effectiveGeneratedViewID(), st.src)
}

func (st *deepViewCardState) effectivePresentationRev() int64 {
	if st == nil || st.presentationRev < 1 {
		return 1
	}
	return st.presentationRev
}

func (st *deepViewCardState) effectiveObservedAt() time.Time {
	if st == nil {
		return time.Time{}
	}
	if st.resultSnapshot != nil && !st.resultSnapshot.ObservedAt.IsZero() {
		return st.resultSnapshot.ObservedAt
	}
	return st.observedAt
}

func (st *deepViewCardState) actionsDisabled(streaming bool) bool {
	return streaming || st.streaming || st.aborted || st.turnClosing || st.degraded
}

func (s *deepViewStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *deepViewStore) touchCard(st *deepViewCardState) {
	s.accessSeq++
	st.lastAccessSeq = s.accessSeq
}

// SetMaxCards sets the bounded LRU cache capacity for cards stored in s.
func (s *deepViewStore) SetMaxCards(limit int) {
	if s == nil {
		return
	}
	if limit <= 0 {
		limit = defaultMaxDeepViewCards
	}
	s.maxCards = limit
	s.evictIfNeeded("")
}

func (s *deepViewStore) cardCapacity() int {
	if s != nil && s.maxCards > 0 {
		return s.maxCards
	}
	return defaultMaxDeepViewCards
}

func (s *deepViewStore) evictIfNeeded(protectKey string) {
	capLimit := s.cardCapacity()
	for len(s.cards) > capLimit {
		var (
			victimKey    string
			victimSeq    uint64
			victimFound  bool
			victimStream bool
		)
		for k, st := range s.cards {
			if k == protectKey {
				continue
			}
			isStream := st.streaming && !st.aborted
			if !victimFound {
				victimKey = k
				victimSeq = st.lastAccessSeq
				victimStream = isStream
				victimFound = true
				continue
			}
			// Prefer evicting non-streaming finalized/aborted cards before active streaming cards.
			if victimStream && !isStream {
				victimKey = k
				victimSeq = st.lastAccessSeq
				victimStream = false
				continue
			}
			if isStream == victimStream && st.lastAccessSeq < victimSeq {
				victimKey = k
				victimSeq = st.lastAccessSeq
			}
		}
		if !victimFound {
			break
		}
		delete(s.cards, victimKey)
	}
}

// cardStateWithScope locates (or creates) the state entry for cardKey, updates
// its scope/provenance, and reconciles its parsed document and local edits.
func (s *deepViewStore) cardStateWithScope(cardKey, src string, scope DeepViewCardScope) *deepViewCardState {
	if s.cards == nil {
		s.cards = map[string]*deepViewCardState{}
	}
	if canonical := scope.CanonicalCardKey(); canonical != "" {
		cardKey = canonical
	}
	if cardKey == "" {
		cardKey = "dv-card"
	}
	st := s.cards[cardKey]
	if st == nil {
		st = newDeepViewCardState()
		st.observedAt = s.now()
		st.presentationRev = 1
		s.cards[cardKey] = st
	}
	st.cardKey = cardKey
	st.ensureMaps()
	s.touchCard(st)

	if sk, ok := scope.StreamKey(); ok {
		cp := sk
		st.streamKey = &cp
		st.workspaceID = sk.WorkspaceID
		st.segmentID = sk.SegmentID
		st.turnID = sk.TurnID
		st.blockIndex = sk.BlockIndex
		st.streaming = true
	} else if srcKey, ok := scope.SourceKey(); ok {
		cp := srcKey
		st.sourceKey = &cp
		st.workspaceID = srcKey.WorkspaceID
		st.segmentID = srcKey.SegmentID
		st.blockIndex = scope.BlockIndex
		st.streaming = false
		st.turnClosing = false
	} else {
		if scope.WorkspaceID != "" {
			st.workspaceID = normalizeDeepViewKeyPart(scope.WorkspaceID, "default")
		}
		if scope.SegmentID != "" {
			st.segmentID = normalizeDeepViewKeyPart(scope.SegmentID, "default")
		}
		st.streaming = scope.Streaming
	}
	if scope.Aborted {
		st.aborted = true
		st.streaming = false
	}
	if scope.SchemaVersion != 0 {
		st.schemaVersion = scope.SchemaVersion
	}

	needsReconcile := st.src != src ||
		st.doc == nil && !st.degraded ||
		st.lastStreaming != scope.Streaming ||
		st.lastFenceOpen != scope.FenceOpen ||
		st.lastSchemaVer != scope.SchemaVersion ||
		st.lastAborted != st.aborted

	if needsReconcile {
		s.reconcileCardState(st, src, scope)
	}
	s.evictIfNeeded(cardKey)
	return st
}

// reconcileCardState parses src with bounded GV-01 limits, preserves the last
// valid partial structure during streaming, follows updated defaults for
// unedited controls, and runs compatibility + constraint validation for all
// user-edited controls.
func (s *deepViewStore) reconcileCardState(st *deepViewCardState, src string, scope DeepViewCardScope) {
	st.src = src
	st.lastStreaming = scope.Streaming
	st.lastFenceOpen = scope.FenceOpen
	st.lastSchemaVer = scope.SchemaVersion
	st.lastAborted = st.aborted

	schemaVer := scope.SchemaVersion
	if schemaVer == 0 {
		schemaVer = model.GeneratedViewSchemaVersion
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(schemaVer) {
		st.degraded = true
		st.degradeReason = fmt.Sprintf("不支持的 DeepUI 视图版本 (schema v%d)", schemaVer)
		st.doc = nil
		return
	}

	lim := deepui.DefaultLimits()
	if len(src) > lim.MaxSourceBytes {
		st.degraded = true
		st.degradeReason = fmt.Sprintf("视图源码超出安全上限 (%d 字节)", lim.MaxSourceBytes)
		st.doc = nil
		return
	}

	// Finalized unclosed fence degrades locally (except when explicitly aborted,
	// where we preserve last valid read-only structure if available).
	if !scope.Streaming && scope.FenceOpen && !st.aborted {
		st.degraded = true
		st.degradeReason = "DeepUI 代码围栏未闭合，已降级为文本显示"
		st.doc = nil
		return
	}

	doc := deepui.ParseWithLimits(src, lim)
	fatalReason := checkNativeDocValidity(doc, lim, scope.Streaming || st.aborted)

	if scope.Streaming {
		if doc != nil && doc.Root != nil && fatalReason == "" {
			st.degraded = false
			st.degradeReason = ""
			s.applyValidDoc(st, doc, src)
			return
		}
		// Keep the last valid partial structure while streaming if the newest chunk
		// momentarily broke syntax or hasn't finished a line yet.
		if st.lastValidDoc != nil && fatalReason == "" {
			st.doc = st.lastValidDoc
			st.degraded = false
			st.degradeReason = ""
			return
		}
		// Hard limit / cycle / unsafe error during streaming degrades cleanly.
		if fatalReason != "" {
			if st.lastValidDoc != nil && isTransientStreamingError(fatalReason) {
				st.doc = st.lastValidDoc
				st.degraded = false
				st.degradeReason = ""
				return
			}
			st.degraded = true
			st.degradeReason = fatalReason
			st.doc = nil
			return
		}
		st.doc = doc
		st.degraded = false
		st.degradeReason = ""
		return
	}

	// Aborted/interrupted turn: retain last valid read-only partial doc if the
	// interrupted tail is malformed, otherwise render parsed partial read-only.
	if st.aborted {
		if doc != nil && doc.Root != nil && fatalReason == "" {
			st.degraded = false
			st.degradeReason = ""
			s.applyValidDoc(st, doc, src)
			return
		}
		if st.lastValidDoc != nil {
			st.doc = st.lastValidDoc
			st.degraded = false
			st.degradeReason = ""
			return
		}
		st.degraded = true
		if fatalReason != "" {
			st.degradeReason = fatalReason
		} else {
			st.degradeReason = "生成已中断，保留可读文本"
		}
		st.doc = nil
		return
	}

	// Finalized card: must be valid within limits and free of cycles/fatal errors.
	if fatalReason != "" {
		st.degraded = true
		st.degradeReason = fatalReason
		st.doc = nil
		return
	}
	if doc == nil || doc.Root == nil {
		st.degraded = true
		st.degradeReason = "视图结构不完整，已降级为文本显示"
		st.doc = nil
		return
	}

	st.degraded = false
	st.degradeReason = ""
	s.applyValidDoc(st, doc, src)
}

func isTransientStreamingError(reason string) bool {
	return strings.HasPrefix(reason, "syntax:") || strings.HasPrefix(reason, "incomplete:")
}

func checkNativeDocValidity(doc *deepui.Doc, lim deepui.Limits, allowPartial bool) string {
	if doc == nil {
		return "空视图文档"
	}
	if doc.StatementCount > lim.MaxStatements {
		return fmt.Sprintf("语句数超出安全上限 (%d)", lim.MaxStatements)
	}
	if len(doc.Problems) > 0 {
		for _, p := range doc.Problems {
			msg := strings.TrimSpace(p.Message)
			if strings.Contains(msg, "refers to itself") || strings.Contains(msg, "cycle") {
				return fmt.Sprintf("检测到循环引用 (第 %d 行)", p.Line)
			}
			if !allowPartial {
				return fmt.Sprintf("syntax: 第 %d 行 %s", p.Line, msg)
			}
			if !strings.HasPrefix(msg, "unknown name ") {
				return fmt.Sprintf("syntax: 第 %d 行 %s", p.Line, msg)
			}
		}
	}
	if !allowPartial && doc.Incomplete {
		return "incomplete: 存在未闭合的语句"
	}
	if doc.Root != nil {
		if reason := validateNativeTreeBounds(doc.Root, lim); reason != "" {
			return reason
		}
	}
	return ""
}

func validateNativeTreeBounds(root *deepui.Node, lim deepui.Limits) string {
	nodeCount := 0
	tableCount := 0
	tableCells := 0
	var walk func(n *deepui.Node, depth int) string
	walk = func(n *deepui.Node, depth int) string {
		if n == nil {
			return ""
		}
		if depth > lim.MaxTreeDepth {
			return fmt.Sprintf("视图层级超出安全上限 (%d)", lim.MaxTreeDepth)
		}
		nodeCount++
		if nodeCount > lim.MaxNodeCount {
			return fmt.Sprintf("视图节点数超出安全上限 (%d)", lim.MaxNodeCount)
		}
		if n.Type == deepui.TypeTable {
			tableCount++
			if len(n.Columns) > lim.MaxTableColumns {
				return fmt.Sprintf("表格列数超出安全上限 (%d)", lim.MaxTableColumns)
			}
			if len(n.Rows) > lim.MaxTableRows {
				return fmt.Sprintf("表格行数超出安全上限 (%d)", lim.MaxTableRows)
			}
			for _, row := range n.Rows {
				tableCells += len(row)
				if tableCells > lim.MaxTableCells {
					return fmt.Sprintf("表格单元格总数超出安全上限 (%d)", lim.MaxTableCells)
				}
			}
		}
		if n.Type == deepui.TypeChoice || n.Type == deepui.TypeOptions {
			if len(n.Options) > lim.MaxOptionsPerControl {
				return fmt.Sprintf("选项数超出安全上限 (%d)", lim.MaxOptionsPerControl)
			}
		}
		for _, ch := range n.Children {
			if r := walk(ch, depth+1); r != "" {
				return r
			}
		}
		return ""
	}
	return walk(root, 1)
}

func (s *deepViewStore) applyValidDoc(st *deepViewCardState, doc *deepui.Doc, src string) {
	initEnv := doc.InitialEnv()
	nextControls := extractDocControlDescriptors(doc, initEnv)
	prevControls := st.controls
	hasPrevControls := len(prevControls) > 0 || st.lastValidDoc != nil

	// 1. Reconcile user-edited controls via strict ID + type + meaning + constraint
	// compatibility checks. Never carry over anonymous controls or fill by position.
	editedIDs := make([]string, 0, len(st.edited))
	for id, isEdited := range st.edited {
		if isEdited {
			editedIDs = append(editedIDs, id)
		}
	}
	slices.Sort(editedIDs)

	for _, id := range editedIDs {
		userVal, hasUserVal := st.values[id]
		if !hasUserVal {
			delete(st.edited, id)
			continue
		}
		nextInfo, existsInNext := nextControls[id]
		if !existsInNext {
			prevInfo := prevControls[id]
			label := prevInfo.Desc.Label
			if label == "" {
				label = id
			}
			st.invalidated[id] = InvalidatedControlInput{
				ControlID:        id,
				Label:            label,
				OldValue:         userVal,
				Reason:           "control_removed",
				Message:          fmt.Sprintf("「%s」在新版本中已移除，原输入（%s）已保留为可恢复草稿", label, formatDisplayValue(userVal)),
				RecoverableDraft: fmt.Sprintf("%s：%s", label, formatDisplayValue(userVal)),
				Timestamp:        s.now(),
			}
			delete(st.values, id)
			delete(st.edited, id)
			continue
		}

		// If the control existed previously, enforce ControlDescriptor.CompatibleWith
		// plus unit semantic compatibility.
		if prevInfo, hadPrev := prevControls[id]; hadPrev {
			compat, reason := controlInfoCompatible(prevInfo, nextInfo)
			if !compat {
				label := nextInfo.Desc.Label
				if label == "" {
					label = prevInfo.Desc.Label
				}
				if label == "" {
					label = id
				}
				st.invalidated[id] = InvalidatedControlInput{
					ControlID:        id,
					Label:            label,
					OldValue:         userVal,
					Reason:           reason,
					Message:          fmt.Sprintf("「%s」控件类型或语义变化（%s），已恢复默认值，原输入（%s）保留在可恢复草稿中", label, humanizeCompatReason(reason), formatDisplayValue(userVal)),
					RecoverableDraft: fmt.Sprintf("%s：%s", label, formatDisplayValue(userVal)),
					Timestamp:        s.now(),
				}
				delete(st.edited, id)
				if defVal, ok := initEnv.Values[id]; ok {
					st.values[id] = defVal
					st.syncWidgetPointers(id, defVal)
				} else {
					delete(st.values, id)
				}
				continue
			}
		} else if !nextInfo.Desc.Stable {
			// Anonymous controls never inherit edited state across revisions.
			delete(st.edited, id)
			if defVal, ok := initEnv.Values[id]; ok {
				st.values[id] = defVal
				st.syncWidgetPointers(id, defVal)
			}
			continue
		}

		// Validate that the user's edited value still satisfies the new constraints
		// (min/max range, allowed options, maxLength, readOnly).
		if ok, reason := validateEditedControlValue(nextInfo, userVal); !ok {
			label := nextInfo.Desc.Label
			if label == "" {
				label = id
			}
			st.invalidated[id] = InvalidatedControlInput{
				ControlID:        id,
				Label:            label,
				OldValue:         userVal,
				Reason:           reason,
				Message:          fmt.Sprintf("「%s」原输入（%s）不满足新约束（%s），已恢复默认值，原输入保留在可恢复草稿中", label, formatDisplayValue(userVal), reason),
				RecoverableDraft: fmt.Sprintf("%s：%s", label, formatDisplayValue(userVal)),
				Timestamp:        s.now(),
			}
			delete(st.edited, id)
			if defVal, ok := initEnv.Values[id]; ok {
				st.values[id] = defVal
				st.syncWidgetPointers(id, defVal)
			} else {
				delete(st.values, id)
			}
			continue
		}

		// Compatible & valid: preserve user's edited value and clear any prior invalidation.
		delete(st.invalidated, id)
		st.syncWidgetPointers(id, userVal)
	}

	// 2. Follow updated defaults for every unedited control.
	for id, defVal := range initEnv.Values {
		if st.edited[id] {
			continue
		}
		st.values[id] = defVal
		st.syncWidgetPointers(id, defVal)
	}

	// 3. Drop stale unedited values for controls that no longer exist.
	if hasPrevControls {
		for id := range st.values {
			if st.edited[id] {
				continue
			}
			if _, exists := initEnv.Values[id]; !exists {
				delete(st.values, id)
			}
		}
	}

	st.doc = doc
	st.lastValidDoc = doc
	st.lastValidSrc = src
	st.controls = nextControls

	// Anonymous controls are valid only within the current presentation revision;
	// clear ephemeral anon widget pointers whenever the source changes so they
	// never carry over by position across revisions (D167, GV-02).
	if hasPrevControls {
		for k := range st.sliders {
			if strings.HasPrefix(k, "anon:") {
				delete(st.sliders, k)
			}
		}
		for k := range st.toggles {
			if strings.HasPrefix(k, "anon:") {
				delete(st.toggles, k)
			}
		}
		for k := range st.inputs {
			if strings.HasPrefix(k, "anon:") {
				delete(st.inputs, k)
			}
		}
	}
}

func controlInfoCompatible(prev, next cardControlInfo) (bool, string) {
	if ok, reason := prev.Desc.CompatibleWith(next.Desc); !ok {
		return false, reason
	}
	prevUnit := strings.TrimSpace(prev.Unit)
	nextUnit := strings.TrimSpace(next.Unit)
	if prevUnit != "" && nextUnit != "" && prevUnit != nextUnit {
		return false, "unit_changed"
	}
	return true, ""
}

func humanizeCompatReason(reason string) string {
	switch reason {
	case "anonymous_control_not_portable":
		return "匿名控件不可跨版本继承"
	case "control_id_mismatch":
		return "控件标识变化"
	case "node_type_changed":
		return "控件类型变化"
	case "value_kind_changed":
		return "值类型变化"
	case "multi_select_mode_changed":
		return "单选/多选模式变化"
	case "semantic_key_changed":
		return "字段语义变化"
	case "unit_changed":
		return "单位语义变化"
	case "control_became_read_only":
		return "控件变为只读"
	default:
		return reason
	}
}

func validateEditedControlValue(info cardControlInfo, v deepui.Value) (bool, string) {
	desc := info.Desc
	if desc.Constraint.ReadOnly {
		return false, "控件已设为只读"
	}
	switch desc.NodeType {
	case model.ProjectedNodeSlider, model.ProjectedNodeNumber:
		if v.Kind != deepui.ValNumber || math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
			return false, "值不再是有效数字"
		}
		pv := model.ProjectedNumber(v.Num, formatGroupedFloat(v.Num))
		if err := desc.ValidateValue(pv); err != nil {
			if desc.Constraint.Min != nil && v.Num < *desc.Constraint.Min {
				return false, fmt.Sprintf("低于下限 %s", formatGroupedFloat(*desc.Constraint.Min))
			}
			if desc.Constraint.Max != nil && v.Num > *desc.Constraint.Max {
				return false, fmt.Sprintf("超过上限 %s", formatGroupedFloat(*desc.Constraint.Max))
			}
			return false, err.Error()
		}
		return true, ""

	case model.ProjectedNodeToggle:
		if v.Kind != deepui.ValBool {
			return false, "值不再是布尔开关"
		}
		return true, ""

	case model.ProjectedNodeInput:
		if v.Kind != deepui.ValString {
			return false, "值不再是文本"
		}
		pv := model.ProjectedString(v.Str)
		if err := desc.ValidateValue(pv); err != nil {
			if desc.Constraint.MaxLength > 0 && utf8.RuneCountInString(v.Str) > desc.Constraint.MaxLength {
				return false, fmt.Sprintf("超出最大长度 %d", desc.Constraint.MaxLength)
			}
			return false, err.Error()
		}
		return true, ""

	case model.ProjectedNodeChoice:
		if desc.Constraint.Multi {
			if v.Kind != deepui.ValList {
				return false, "多选控件需要列表值"
			}
			if !desc.Constraint.AllowCustom && len(info.Options) > 0 {
				for _, item := range v.List {
					if !choiceValueAllowed(info.Options, item) {
						return false, fmt.Sprintf("选项 %q 已不在可选范围内", item.String())
					}
				}
			}
			return true, ""
		}
		if v.Kind == deepui.ValList {
			return false, "单选控件不接受多选列表"
		}
		if !desc.Constraint.AllowCustom && len(info.Options) > 0 {
			if !choiceValueAllowed(info.Options, v) {
				return false, fmt.Sprintf("选项 %q 已不在可选范围内", v.String())
			}
		}
		return true, ""
	}
	return true, ""
}

func choiceValueAllowed(opts []deepui.Option, candidate deepui.Value) bool {
	for _, opt := range opts {
		if deepValEqual(opt.ChoiceValue(), candidate) {
			return true
		}
	}
	return false
}

// extractDocControlDescriptors builds deterministic GV-01 ControlDescriptors
// for every interactive control in doc so compatibility and constraint checks
// use the exact same rules across native cards and GV-01 projections.
func extractDocControlDescriptors(doc *deepui.Doc, env deepui.Env) map[string]cardControlInfo {
	out := map[string]cardControlInfo{}
	if doc == nil || doc.Root == nil {
		return out
	}
	var walk func(n *deepui.Node, path string)
	walk = func(n *deepui.Node, path string) {
		if n == nil {
			return
		}
		stableID := strings.TrimSpace(n.ID)
		if stableID == "" && doc.DeclaredNames != nil {
			if decl := strings.TrimSpace(doc.DeclaredNames[n]); decl != "" && decl != "root" {
				stableID = decl
			}
		}
		isStable := stableID != ""
		switch n.Type {
		case deepui.TypeSlider, deepui.TypeNumber:
			if isStable {
				nodeType := model.ProjectedNodeSlider
				if n.Type == deepui.TypeNumber {
					nodeType = model.ProjectedNodeNumber
				}
				var minPtr, maxPtr, stepPtr *float64
				if n.Min.IsSet() {
					v := resolveFloat(n.Min, env, 0)
					minPtr = &v
				}
				if n.Max.IsSet() {
					v := resolveFloat(n.Max, env, 0)
					maxPtr = &v
				}
				if n.Step.IsSet() {
					v := resolveFloat(n.Step, env, 0)
					stepPtr = &v
				}
				defNum := resolveFloat(n.Value, env, 0)
				out[stableID] = cardControlInfo{
					Desc: model.ControlDescriptor{
						ControlID:    stableID,
						EphemeralID:  "anon/" + path,
						Stable:       true,
						NodeType:     nodeType,
						Label:        n.Label,
						ValueKind:    model.ControlValueNumber,
						DefaultValue: model.ProjectedNumber(defNum, formatGroupedFloat(defNum)),
						Constraint: model.ControlConstraint{
							Min:  minPtr,
							Max:  maxPtr,
							Step: stepPtr,
						},
					},
					Unit: n.Unit,
				}
			}

		case deepui.TypeToggle:
			if isStable {
				defBool := false
				if v, ok := env.Values[stableID]; ok && v.Kind == deepui.ValBool {
					defBool = v.Bool
				}
				out[stableID] = cardControlInfo{
					Desc: model.ControlDescriptor{
						ControlID:    stableID,
						EphemeralID:  "anon/" + path,
						Stable:       true,
						NodeType:     model.ProjectedNodeToggle,
						Label:        n.Label,
						ValueKind:    model.ControlValueBool,
						DefaultValue: model.ProjectedBool(defBool),
					},
				}
			}

		case deepui.TypeInput:
			if isStable {
				defStr := ""
				if v, ok := env.Values[stableID]; ok {
					defStr = v.String()
				}
				out[stableID] = cardControlInfo{
					Desc: model.ControlDescriptor{
						ControlID:    stableID,
						EphemeralID:  "anon/" + path,
						Stable:       true,
						NodeType:     model.ProjectedNodeInput,
						Label:        n.Label,
						ValueKind:    model.ControlValueString,
						DefaultValue: model.ProjectedString(defStr),
						Constraint: model.ControlConstraint{
							MaxLength: n.MaxLength,
							ReadOnly:  n.ReadOnly,
						},
					},
				}
			}

		case deepui.TypeChoice:
			if isStable {
				allowed := make([]string, 0, len(n.Options))
				for _, opt := range n.Options {
					allowed = append(allowed, opt.ChoiceValue().String())
				}
				valKind := model.ControlValueString
				if n.Multi {
					valKind = model.ControlValueStringList
				}
				defVal := model.ProjectedString("")
				if v, ok := env.Values[stableID]; ok {
					defVal = model.ProjectedString(v.String())
				}
				out[stableID] = cardControlInfo{
					Desc: model.ControlDescriptor{
						ControlID:    stableID,
						EphemeralID:  "anon/" + path,
						Stable:       true,
						NodeType:     model.ProjectedNodeChoice,
						Label:        n.Label,
						ValueKind:    valKind,
						DefaultValue: defVal,
						Constraint: model.ControlConstraint{
							Multi:         n.Multi,
							AllowCustom:   n.AllowCustom,
							AllowedValues: allowed,
						},
					},
					Options: slices.Clone(n.Options),
				}
			}
		}

		for i, ch := range n.Children {
			walk(ch, fmt.Sprintf("%s.%d", path, i))
		}
	}
	walk(doc.Root, "n0")
	return out
}

// stableNodeStateKey computes a card-relative stable key for tabs, tables, and
// collapsible steps so their UI state survives stream->final cardKey migration.
func stableNodeStateKey(doc *deepui.Doc, node *deepui.Node, relPath string) string {
	if node != nil {
		if id := strings.TrimSpace(node.ID); id != "" {
			return "id:" + id
		}
		if doc != nil && doc.DeclaredNames != nil {
			if name := strings.TrimSpace(doc.DeclaredNames[node]); name != "" && name != "root" {
				return "decl:" + name
			}
		}
	}
	return "path:" + relPath
}

// --- Turn Migration, Abort, Workspace Cleanup, and Inspection ---

func turnMigrationGuardKey(ws, seg, turnID string) string {
	return normalizeDeepViewKeyPart(ws, "default") + "|" +
		normalizeDeepViewKeyPart(seg, "default") + "|" +
		normalizeDeepViewKeyPart(turnID, "turn")
}

// MarkStreamTurnClosing marks in-flight streaming cards for (ws, seg, turnID)
// as awaiting their finalized HistoryMessage while keeping actions disabled.
func (s *deepViewStore) MarkStreamTurnClosing(ws, seg, turnID string) {
	if s == nil || strings.TrimSpace(turnID) == "" {
		return
	}
	normWS := normalizeDeepViewKeyPart(ws, "default")
	normSeg := normalizeDeepViewKeyPart(seg, "default")
	normTurn := normalizeDeepViewKeyPart(turnID, "turn")
	for _, st := range s.cards {
		if st.streamKey != nil &&
			st.streamKey.WorkspaceID == normWS &&
			st.streamKey.SegmentID == normSeg &&
			st.streamKey.TurnID == normTurn {
			st.turnClosing = true
		}
	}
}

// MigrateStreamTurnToMessage performs the single one-time handoff of all
// streaming card states belonging to (ws, seg, turnID) to their finalized
// GeneratedViewSourceKeys under finalMsgID. Duplicate completion events for the
// same turn are strictly idempotent no-ops (GV-02, D167).
func (s *deepViewStore) MigrateStreamTurnToMessage(ws, seg, turnID, finalSeg, finalMsgID, finalMarkdown string, now time.Time) ([]model.GeneratedViewStreamMigration, bool) {
	if s == nil || strings.TrimSpace(turnID) == "" || strings.TrimSpace(finalMsgID) == "" {
		return nil, false
	}
	if s.migratedTurns == nil {
		s.migratedTurns = map[string]bool{}
	}
	if s.migratedStreams == nil {
		s.migratedStreams = map[string]model.GeneratedViewStreamMigration{}
	}
	if s.abortedTurns != nil && s.abortedTurns[turnMigrationGuardKey(ws, seg, turnID)] {
		return nil, false
	}
	guardKey := turnMigrationGuardKey(ws, seg, turnID)
	if s.migratedTurns[guardKey] {
		return nil, false
	}

	normWS := normalizeDeepViewKeyPart(ws, "default")
	normSeg := normalizeDeepViewKeyPart(seg, "default")
	normTurn := normalizeDeepViewKeyPart(turnID, "turn")
	if strings.TrimSpace(finalSeg) == "" {
		finalSeg = normSeg
	} else {
		finalSeg = normalizeDeepViewKeyPart(finalSeg, normSeg)
	}
	normMsg := normalizeDeepViewKeyPart(finalMsgID, "msg")

	// Extract finalized deepui blocks (if markdown is supplied) so migrated cards
	// reconcile immediately against their final source.
	var finalBlocks []deepui.MessageBlock
	if strings.TrimSpace(finalMarkdown) != "" {
		for _, blk := range deepui.ExtractMessageBlocks(finalMarkdown, deepui.ProjectOptions{}) {
			if blk.Kind == deepui.MessageBlockDeepUI {
				finalBlocks = append(finalBlocks, blk)
			}
		}
	}

	type streamMatch struct {
		oldKey string
		st     *deepViewCardState
	}
	var matches []streamMatch
	for k, st := range s.cards {
		if st.streamKey != nil &&
			st.streamKey.WorkspaceID == normWS &&
			st.streamKey.SegmentID == normSeg &&
			st.streamKey.TurnID == normTurn {
			matches = append(matches, streamMatch{oldKey: k, st: st})
		}
	}
	// Mark migrated even when no deepui cards existed in the turn so duplicate
	// completions stay idempotent.
	s.migratedTurns[guardKey] = true
	if len(matches) == 0 {
		return nil, false
	}

	slices.SortFunc(matches, func(a, b streamMatch) int {
		return cmp.Compare(a.st.streamKey.BlockIndex, b.st.streamKey.BlockIndex)
	})

	if now.IsZero() {
		now = s.now()
	}

	migrations := make([]model.GeneratedViewStreamMigration, 0, len(matches))
	for _, m := range matches {
		sk := *m.st.streamKey
		oldCanonical := sk.CanonicalKey()
		if _, already := s.migratedStreams[oldCanonical]; already {
			continue
		}
		blockID := fmt.Sprintf("dv-%d", sk.BlockIndex)
		finalSourceKey := model.GeneratedViewSourceKey{
			WorkspaceID: normWS,
			SegmentID:   finalSeg,
			MessageID:   normMsg,
			BlockID:     blockID,
		}
		finalCanonical := finalSourceKey.CanonicalKey()

		// Move card state from provisional streaming key to finalized source key.
		// Never overwrite an already-migrated card on the destination key.
		delete(s.cards, m.oldKey)
		if _, exists := s.cards[finalCanonical]; !exists {
			st := m.st
			st.cardKey = finalCanonical
			st.streamKey = nil
			st.migratedFrom = &sk
			st.sourceKey = &finalSourceKey
			st.workspaceID = finalSourceKey.WorkspaceID
			st.segmentID = finalSourceKey.SegmentID
			st.streaming = false
			st.turnClosing = false
			st.aborted = false
			for tk, ref := range st.selectedRowRefs {
				ref.CardKey = finalCanonical
				cp := finalSourceKey
				ref.SourceKey = &cp
				st.selectedRowRefs[tk] = ref
			}
			s.touchCard(st)
			s.cards[finalCanonical] = st

			// Reconcile immediately against the corresponding final markdown block if present.
			if sk.BlockIndex >= 0 && sk.BlockIndex < len(finalBlocks) {
				blk := finalBlocks[sk.BlockIndex]
				schemaVer := blk.SchemaVersion
				if blk.Layout != nil && blk.Layout.Degraded {
					for _, reason := range blk.Layout.DegradeReasons {
						if strings.HasPrefix(reason, "unsupported_schema_version:") {
							schemaVer = -1
							break
						}
					}
				}
				scope := DeepViewCardScope{
					WorkspaceID:   finalSourceKey.WorkspaceID,
					SegmentID:     finalSourceKey.SegmentID,
					MessageID:     finalSourceKey.MessageID,
					BlockIndex:    sk.BlockIndex,
					BlockID:       blockID,
					SchemaVersion: schemaVer,
					Streaming:     false,
					FenceOpen:     !blk.Closed,
				}
				s.reconcileCardState(st, blk.RawSource, scope)
			}
		}

		mig := model.GeneratedViewStreamMigration{
			StreamKey:      sk,
			FinalSourceKey: finalSourceKey,
			MigratedAt:     now.UTC(),
		}
		s.migratedStreams[oldCanonical] = mig
		migrations = append(migrations, mig)
	}
	return migrations, len(migrations) > 0
}

// AbortStreamTurn releases all temporary streaming card entries for an
// interrupted/cancelled turn and records the turn as aborted so late events
// cannot migrate or execute residual actions (GV-02-2).
func (s *deepViewStore) AbortStreamTurn(ws, seg, turnID string) int {
	if s == nil || strings.TrimSpace(turnID) == "" {
		return 0
	}
	if s.abortedTurns == nil {
		s.abortedTurns = map[string]bool{}
	}
	guardKey := turnMigrationGuardKey(ws, seg, turnID)
	s.abortedTurns[guardKey] = true

	normWS := normalizeDeepViewKeyPart(ws, "default")
	normSeg := normalizeDeepViewKeyPart(seg, "default")
	normTurn := normalizeDeepViewKeyPart(turnID, "turn")
	removed := 0
	for k, st := range s.cards {
		if st.streamKey != nil &&
			st.streamKey.WorkspaceID == normWS &&
			st.streamKey.SegmentID == normSeg &&
			st.streamKey.TurnID == normTurn {
			delete(s.cards, k)
			removed++
		}
	}
	return removed
}

// MarkStreamTurnAborted marks currently displayed streaming cards as aborted
// (read-only, zero executable controls) without immediately deleting them while
// their interrupted text is still on screen.
func (s *deepViewStore) MarkStreamTurnAborted(ws, seg, turnID string) int {
	if s == nil || strings.TrimSpace(turnID) == "" {
		return 0
	}
	if s.abortedTurns == nil {
		s.abortedTurns = map[string]bool{}
	}
	s.abortedTurns[turnMigrationGuardKey(ws, seg, turnID)] = true

	normWS := normalizeDeepViewKeyPart(ws, "default")
	normSeg := normalizeDeepViewKeyPart(seg, "default")
	normTurn := normalizeDeepViewKeyPart(turnID, "turn")
	marked := 0
	for _, st := range s.cards {
		if st.streamKey != nil &&
			st.streamKey.WorkspaceID == normWS &&
			st.streamKey.SegmentID == normSeg &&
			st.streamKey.TurnID == normTurn {
			st.aborted = true
			st.streaming = false
			st.turnClosing = false
			marked++
		}
	}
	return marked
}

// ReleaseWorkspace evicts all cached card state (streaming and finalized) bound
// to workspaceID so switching workspaces releases memory and prevents cross-scope
// leakage (GV-02 step 1).
func (s *deepViewStore) ReleaseWorkspace(workspaceID string) int {
	if s == nil || strings.TrimSpace(workspaceID) == "" {
		return 0
	}
	normWS := normalizeDeepViewKeyPart(workspaceID, "default")
	removed := 0
	for k, st := range s.cards {
		if st.workspaceID == normWS ||
			(st.streamKey != nil && st.streamKey.WorkspaceID == normWS) ||
			(st.sourceKey != nil && st.sourceKey.WorkspaceID == normWS) {
			delete(s.cards, k)
			removed++
		}
	}
	prefix := normWS + "|"
	for k := range s.migratedTurns {
		if strings.HasPrefix(k, prefix) {
			delete(s.migratedTurns, k)
		}
	}
	for k := range s.abortedTurns {
		if strings.HasPrefix(k, prefix) {
			delete(s.abortedTurns, k)
		}
	}
	for k, mig := range s.migratedStreams {
		if mig.StreamKey.WorkspaceID == normWS {
			delete(s.migratedStreams, k)
		}
	}
	return removed
}

// CardCount returns the number of card states currently held in memory.
func (s *deepViewStore) CardCount() int {
	if s == nil {
		return 0
	}
	return len(s.cards)
}

// StreamingCardCount returns the number of active streaming card states held in memory.
func (s *deepViewStore) StreamingCardCount() int {
	if s == nil {
		return 0
	}
	n := 0
	for _, st := range s.cards {
		if st.streamKey != nil {
			n++
		}
	}
	return n
}

// SetTableFilter updates the client-local column filter for one table in a card
// without triggering any model call or business query.
func (s *deepViewStore) SetTableFilter(cardKey, tableKey, colKey, value string) bool {
	if s == nil {
		return false
	}
	st := s.cards[cardKey]
	if st == nil {
		return false
	}
	st.ensureMaps()
	st.tableFilterCol[tableKey] = strings.TrimSpace(colKey)
	st.tableFilterVal[tableKey] = strings.TrimSpace(value)
	if ptr := st.tableFilterInput[tableKey]; ptr != nil {
		*ptr = st.tableFilterVal[tableKey]
	} else {
		v := st.tableFilterVal[tableKey]
		st.tableFilterInput[tableKey] = &v
	}
	if st.tableFilterVal[tableKey] != "" {
		st.tableFilterOpen[tableKey] = true
	}
	st.localStateVersion++
	s.touchCard(st)
	return true
}

// SetTableSort updates the client-local sort column and direction for one table.
func (s *deepViewStore) SetTableSort(cardKey, tableKey string, colIdx int, asc bool) bool {
	if s == nil {
		return false
	}
	st := s.cards[cardKey]
	if st == nil {
		return false
	}
	st.ensureMaps()
	st.sortCol[tableKey] = colIdx
	st.sortAsc[tableKey] = asc
	st.localStateVersion++
	s.touchCard(st)
	return true
}

// AttachSnapshot binds an immutable GV-01 factual ResultSnapshot to cardKey so
// both the inline card and expanded side App share exact GeneratedViewID,
// SnapshotID, ObservedAt, Coverage, TrustLevel, and row object references.
func (s *deepViewStore) AttachSnapshot(cardKey string, snap model.GeneratedViewResultSnapshot, presentationRev int64, fieldMappings []model.FieldMapping) bool {
	if s == nil {
		return false
	}
	st := s.cards[cardKey]
	if st == nil {
		return false
	}
	cp := snap
	if len(snap.Objects) > 0 {
		cp.Objects = slices.Clone(snap.Objects)
	}
	if len(snap.ApprovedFields) > 0 {
		cp.ApprovedFields = slices.Clone(snap.ApprovedFields)
	}
	if len(snap.ProjectedRows) > 0 {
		cp.ProjectedRows = make([]map[string]model.ProjectedValue, len(snap.ProjectedRows))
		for i, row := range snap.ProjectedRows {
			clonedRow := make(map[string]model.ProjectedValue, len(row))
			for k, v := range row {
				clonedRow[k] = v.Clone()
			}
			cp.ProjectedRows[i] = clonedRow
		}
	}
	st.resultSnapshot = &cp
	if strings.TrimSpace(cp.DefinitionID) != "" {
		st.generatedViewID = strings.TrimSpace(cp.DefinitionID)
	}
	if strings.TrimSpace(cp.SnapshotID) != "" {
		st.snapshotID = strings.TrimSpace(cp.SnapshotID)
	}
	if !cp.ObservedAt.IsZero() {
		st.observedAt = cp.ObservedAt
	}
	if presentationRev >= 1 {
		st.presentationRev = presentationRev
	} else if st.presentationRev < 1 && cp.CompatiblePresentationRev >= 1 {
		st.presentationRev = cp.CompatiblePresentationRev
	}
	if len(cp.Objects) > 0 {
		st.rowObjectRefs = make(map[int]model.GeneratedViewObjectRef, len(cp.Objects))
		for i, obj := range cp.Objects {
			st.rowObjectRefs[i] = obj
		}
	}
	if len(fieldMappings) > 0 {
		st.fieldMappings = slices.Clone(fieldMappings)
	}
	st.localStateVersion++
	s.touchCard(st)
	return true
}

// ApplyPresentationRevision reconciles a new presentation layout revision onto
// cardKey while keeping any attached factual ResultSnapshot 100% immutable (D167).
func (s *deepViewStore) ApplyPresentationRevision(cardKey, newSrc string, nextRev int64) bool {
	if s == nil {
		return false
	}
	st := s.cards[cardKey]
	if st == nil {
		return false
	}
	// Preserve existing snapshotID & resultSnapshot verbatim before reconciling layout.
	if st.snapshotID == "" {
		st.snapshotID = st.effectiveSnapshotID()
	}
	if st.generatedViewID == "" {
		st.generatedViewID = st.effectiveGeneratedViewID()
	}
	scope := DeepViewCardScope{
		WorkspaceID:   st.workspaceID,
		SegmentID:     st.segmentID,
		BlockIndex:    st.blockIndex,
		SchemaVersion: st.schemaVersion,
		Streaming:     false,
		FenceOpen:     false,
	}
	if st.sourceKey != nil {
		scope.WorkspaceID = st.sourceKey.WorkspaceID
		scope.SegmentID = st.sourceKey.SegmentID
		scope.MessageID = st.sourceKey.MessageID
		scope.BlockID = st.sourceKey.BlockID
	}
	s.reconcileCardState(st, newSrc, scope)
	if nextRev > st.presentationRev {
		st.presentationRev = nextRev
	} else {
		st.presentationRev = st.effectivePresentationRev() + 1
	}
	st.localStateVersion++
	s.touchCard(st)
	return !st.degraded
}

// Snapshot returns a read-only copy of the card state at cardKey for tests and diagnostics.
func (s *deepViewStore) Snapshot(cardKey string) (DeepViewCardSnapshot, bool) {
	if s == nil {
		return DeepViewCardSnapshot{}, false
	}
	st := s.cards[cardKey]
	if st == nil {
		return DeepViewCardSnapshot{}, false
	}
	snap := DeepViewCardSnapshot{
		CardKey:         cardKey,
		WorkspaceID:     st.workspaceID,
		SegmentID:       st.segmentID,
		TurnID:          st.turnID,
		GeneratedViewID: st.effectiveGeneratedViewID(),
		SnapshotID:      st.effectiveSnapshotID(),
		PresentationRev: st.effectivePresentationRev(),
		ObservedAt:      st.effectiveObservedAt(),
		Streaming:       st.streaming,
		Aborted:         st.aborted,
		Degraded:        st.degraded,
		DegradeReason:   st.degradeReason,
		Dirty:           st.dirty,
		Values:          make(map[string]deepui.Value, len(st.values)),
		Edited:          make(map[string]bool, len(st.edited)),
		Invalidated:     make(map[string]InvalidatedControlInput, len(st.invalidated)),
		SelectedRows:    make(map[string]DeepViewRowRef, len(st.selectedRowRefs)),
		TableFilterCol:  make(map[string]string, len(st.tableFilterCol)),
		TableFilterVal:  make(map[string]string, len(st.tableFilterVal)),
		SortCol:         make(map[string]int, len(st.sortCol)),
		SortAsc:         make(map[string]bool, len(st.sortAsc)),
		TabSelected:     make(map[string]int, len(st.tabSelected)),
	}
	if st.sourceKey != nil {
		cp := *st.sourceKey
		snap.SourceKey = &cp
	}
	if st.streamKey != nil {
		cp := *st.streamKey
		snap.StreamKey = &cp
	}
	for k, v := range st.values {
		snap.Values[k] = v
	}
	for k, v := range st.edited {
		snap.Edited[k] = v
	}
	for k, v := range st.invalidated {
		snap.Invalidated[k] = v
	}
	for k, v := range st.selectedRowRefs {
		snap.SelectedRows[k] = v
	}
	for k, v := range st.tableFilterCol {
		snap.TableFilterCol[k] = v
	}
	for k, v := range st.tableFilterVal {
		snap.TableFilterVal[k] = v
	}
	for k, v := range st.sortCol {
		snap.SortCol[k] = v
	}
	for k, v := range st.sortAsc {
		snap.SortAsc[k] = v
	}
	for k, ptr := range st.tabSelected {
		if ptr != nil {
			snap.TabSelected[k] = *ptr
		}
	}
	return snap, true
}

func isAbortedStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "cancelled", "canceled", "aborted", "interrupted", "error", "failed", "timeout":
		return true
	default:
		return false
	}
}

// renderPendingDeepViewDraftBar renders the non-clobbering confirmation bar
// above the composer whenever a DeepUI card option/submit/row-quote arrives
// while the owner already has draft text in the composer (GV-02 step 3).
func (s *State) renderPendingDeepViewDraftBar(c *ui.Context, colors palette) {
	if s.pendingDeepViewDraft == nil {
		return
	}
	prop := *s.pendingDeepViewDraft
	sourceLabel := strings.TrimSpace(prop.SourceLabel)
	if sourceLabel == "" {
		sourceLabel = "卡片内容"
	}
	preview := strings.ReplaceAll(strings.TrimSpace(prop.Text), "\n", " · ")
	if utf8.RuneCountInString(preview) > 84 {
		preview = truncateRunes(preview, 84)
	}
	ui.Column(c.Key("deepview-draft-protect-bar")).
		FillWidth().
		Padding(7, 9).
		Gap(6).
		Radius(10).
		Background(colors.AccentSoft).
		Border(1, colors.Accent.Alpha(0.28)).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Icon(c, iconInfo).FontSize(13).TextColor(colors.Accent).Shrink(0)
				ui.Text(c, fmt.Sprintf("已有草稿，%s未覆盖：%s", sourceLabel, preview)).
					FontSize(12).
					LineHeight(1.4).
					TextColor(colors.Text).
					Grow(1).
					MinWidth(0).
					MaxLines(2).
					Ellipsis("…")
			})
			ui.Row(c).FillWidth().Justify(ui.End).AlignItems(ui.Center).Gap(6).Children(func() {
				if uiButton(c, "dv-draft-append", "追加到草稿", nil, btnPrimary, colors, false).Clicked() {
					snippet := strings.TrimSpace(prop.Text)
					if snippet != "" {
						if strings.TrimSpace(s.chatInput) == "" {
							s.chatInput = snippet
						} else {
							s.chatInput = strings.TrimRight(s.chatInput, "\n") + "\n" + snippet
						}
					}
					s.pendingDeepViewDraft = nil
				}
				if uiButton(c, "dv-draft-replace", "替换草稿", nil, btnGhost, colors, false).Clicked() {
					if snippet := strings.TrimSpace(prop.Text); snippet != "" {
						s.chatInput = snippet
					}
					s.pendingDeepViewDraft = nil
				}
				if uiButton(c, "dv-draft-dismiss", "取消", nil, btnGhost, colors, false).Clicked() {
					s.pendingDeepViewDraft = nil
				}
			})
		})
}
