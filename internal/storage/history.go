package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"dorothy/internal/model"
)

// ErrInvalidSourceMessage is returned by VerifyMasterMessage when the target
// message ID does not exist or was not spoken by master (D41).
var ErrInvalidSourceMessage = errors.New("storage: invalid source message")

const zeroWidthEscape = "\u200b"

var (
	msgHeaderRegex      = regexp.MustCompile(`^## \[msg:(\d{4}-\d{2}-\d{2}#\d{3,})\] (\S+) (master|dot|system)$`)
	msgIDRegex          = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})#(\d{3,})$`)
	dayFileRegex        = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.md$`)
	segmentCommentRegex = regexp.MustCompile(`^<!-- segment:(.*?) -->$`)
	summaryCommentRegex = regexp.MustCompile(`^<!-- summary:(.*?) -->$`)
	metaCommentRegex    = regexp.MustCompile(`^<!-- meta:(.*) -->$`)

	msgHeaderPrefix      = []byte("## [msg:")
	segmentCommentPrefix = []byte("<!-- segment:")
	summaryCommentPrefix = []byte("<!-- summary:")
	metaCommentPrefix    = []byte("<!-- meta:")
	commentSuffix        = []byte(" -->")
)

type triggerMetaOnly struct {
	TriggerID string `json:"trigger_id"`
}

type triggerIndexEntry struct {
	date  string
	msgID string
}

type historyMeta struct {
	OwnerSpan      *model.OwnerSpan  `json:"owner_span,omitempty"`
	Kind           model.MessageKind `json:"kind,omitempty"`
	Thought        string            `json:"thought,omitempty"`
	ThoughtSeconds int               `json:"thought_seconds,omitempty"`
	Tools          []model.ToolStep  `json:"tools,omitempty"`
	ReminderID     string            `json:"reminder_id,omitempty"`
	TriggerID      string            `json:"trigger_id,omitempty"`
	RotationReason string            `json:"rotation_reason,omitempty"`
	ReplyToMsgID   string            `json:"reply_to_msg_id,omitempty"`
}

func (m historyMeta) isEmpty() bool {
	return m.OwnerSpan == nil && m.Kind == "" &&
		m.Thought == "" &&
		m.ThoughtSeconds == 0 &&
		len(m.Tools) == 0 &&
		m.ReminderID == "" &&
		m.TriggerID == "" &&
		m.RotationReason == "" &&
		m.ReplyToMsgID == ""
}

// HistoryLog manages daily append-only Markdown conversation files under historyDir
// as well as D162 per-segment Markdown archives under historyDir/segments/.
//
// HistoryLog assumes single-writer ownership of historyDir (enforced in production
// by storage.Open's bbolt file lock). Concurrent writes from other HistoryLog
// instances or external processes are not observed by cached in-memory state
// (seqByDate and the lazily hydrated triggerIndex).
type HistoryLog struct {
	dir                string
	mu                 sync.RWMutex
	seqByDate          map[string]int
	triggerIndex       map[string]triggerIndexEntry
	triggerIndexLoaded bool
	nowFunc            func() time.Time
	segDocs            *SegmentDocStore
}

type dayFile struct {
	date string
	path string
}

// NewHistoryLog initializes a HistoryLog rooted at historyDir, creating the
// directory if needed and indexing today's existing message sequence.
func NewHistoryLog(historyDir string) (*HistoryLog, error) {
	return NewHistoryLogWithNow(historyDir, nil)
}

// NewHistoryLogWithNow initializes a HistoryLog using an injectable clock so
// daily log partitioning and timestamps follow a controllable clock (P2-05).
func NewHistoryLogWithNow(historyDir string, nowFn func() time.Time) (*HistoryLog, error) {
	if strings.TrimSpace(historyDir) == "" {
		return nil, errors.New("storage: historyDir is required")
	}
	cleanDir := filepath.Clean(historyDir)
	if err := os.MkdirAll(cleanDir, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create history dir %q: %w", cleanDir, err)
	}
	segDocs, err := NewSegmentDocStore(filepath.Join(cleanDir, "segments"))
	if err != nil {
		return nil, err
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	h := &HistoryLog{
		dir:       cleanDir,
		seqByDate: make(map[string]int),
		nowFunc:   nowFn,
		segDocs:   segDocs,
	}

	today := h.nowFunc().Format("2006-01-02")
	maxSeq, err := h.scanMaxSeqForDate(today)
	if err != nil {
		return nil, err
	}
	h.seqByDate[today] = maxSeq
	return h, nil
}

// Segments returns the D162 per-segment Markdown store rooted under history/segments/.
func (h *HistoryLog) Segments() *SegmentDocStore {
	if h == nil {
		return nil
	}
	return h.segDocs
}

// SetNowFunc updates the clock used by HistoryLog for future appends.
func (h *HistoryLog) SetNowFunc(fn func() time.Time) {
	if h == nil {
		return
	}
	if fn == nil {
		fn = time.Now
	}
	h.mu.Lock()
	h.nowFunc = fn
	h.mu.Unlock()
}

// Append appends a single message to today's Markdown file, assigning the next
// monotonic daily ID (YYYY-MM-DD#NNN) without modifying any earlier entries.
func (h *HistoryLog) Append(speaker model.Speaker, text, segmentID, summary string) (model.HistoryMessage, error) {
	return h.AppendMessage(model.HistoryMessage{
		Speaker:       speaker,
		Text:          text,
		SegmentID:     segmentID,
		ResultSummary: summary,
	})
}

// AppendMessage appends a rich HistoryMessage (including optional process
// metadata such as Kind, Thought, Tools, ReminderID, or RotationReason) to
// today's Markdown file, assigning the next monotonic daily ID.
func (h *HistoryLog) AppendMessage(msg model.HistoryMessage) (model.HistoryMessage, error) {
	switch msg.Speaker {
	case model.SpeakerMaster, model.SpeakerDot, model.SpeakerSystem:
	default:
		return model.HistoryMessage{}, fmt.Errorf("storage: invalid speaker %q", msg.Speaker)
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.nowFunc().Truncate(time.Second)
	dateStr := now.Format("2006-01-02")

	currentSeq, ok := h.seqByDate[dateStr]
	if !ok {
		scanned, err := h.scanMaxSeqForDate(dateStr)
		if err != nil {
			return model.HistoryMessage{}, err
		}
		currentSeq = scanned
	}
	nextSeq := currentSeq + 1
	msgID := fmt.Sprintf("%s#%03d", dateStr, nextSeq)

	cleanSeg := sanitizeCommentValue(msg.SegmentID)
	cleanSum := sanitizeCommentValue(msg.ResultSummary)
	normText := normalizeNewlines(msg.Text)
	if !msg.OwnerSpan.ValidFor(normText) {
		return model.HistoryMessage{}, ErrInvalidSourceMessage
	}
	escapedBody := escapeBodyHeaders(normText)

	var toolsCopy []model.ToolStep
	if len(msg.Tools) > 0 {
		toolsCopy = make([]model.ToolStep, len(msg.Tools))
		copy(toolsCopy, msg.Tools)
	}

	meta := historyMeta{
		OwnerSpan:      msg.OwnerSpan,
		Kind:           msg.Kind,
		Thought:        msg.Thought,
		ThoughtSeconds: msg.ThoughtSeconds,
		Tools:          toolsCopy,
		ReminderID:     msg.ReminderID,
		TriggerID:      strings.TrimSpace(msg.TriggerID),
		RotationReason: msg.RotationReason,
		ReplyToMsgID:   strings.TrimSpace(msg.ReplyToMsgID),
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("## [msg:%s] %s %s\n", msgID, now.Format(time.RFC3339), msg.Speaker))
	if cleanSeg != "" {
		b.WriteString(fmt.Sprintf("<!-- segment:%s -->\n", cleanSeg))
	}
	if cleanSum != "" {
		b.WriteString(fmt.Sprintf("<!-- summary:%s -->\n", cleanSum))
	}
	if !meta.isEmpty() {
		rawMeta, err := json.Marshal(meta)
		if err != nil {
			return model.HistoryMessage{}, fmt.Errorf("storage: marshal history meta: %w", err)
		}
		safeMeta := strings.ReplaceAll(string(rawMeta), "-->", `--\u003e`)
		safeMeta = strings.ReplaceAll(safeMeta, "\r", "")
		safeMeta = strings.ReplaceAll(safeMeta, "\n", "")
		b.WriteString(fmt.Sprintf("<!-- meta:%s -->\n", safeMeta))
	}
	b.WriteString(escapedBody)
	b.WriteString("\n\n")

	filePath := filepath.Join(h.dir, dateStr+".md")
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: open history file %q: %w", filePath, err)
	}
	_, writeErr := f.WriteString(b.String())
	closeErr := f.Close()
	if writeErr != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: append history file %q: %w", filePath, writeErr)
	}
	if closeErr != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: close history file %q: %w", filePath, closeErr)
	}

	h.seqByDate[dateStr] = nextSeq
	if h.triggerIndexLoaded && meta.TriggerID != "" {
		setTriggerIndexEntry(h.triggerIndex, meta.TriggerID, dateStr, msgID)
	}

	return model.HistoryMessage{
		ID:             msgID,
		Timestamp:      now,
		Speaker:        msg.Speaker,
		Text:           normText,
		ResultSummary:  cleanSum,
		SegmentID:      cleanSeg,
		Kind:           meta.Kind,
		Thought:        meta.Thought,
		ThoughtSeconds: meta.ThoughtSeconds,
		Tools:          toolsCopy,
		ReminderID:     meta.ReminderID,
		TriggerID:      meta.TriggerID,
		RotationReason: meta.RotationReason,
		ReplyToMsgID:   meta.ReplyToMsgID,
		OwnerSpan:      meta.OwnerSpan,
	}, nil
}

// FindByTriggerID searches daily history files newest-first for a message
// tagged with triggerID so crash recovery never duplicates an already-written
// reminder record (P2-05, V2-35).
//
// Once hydrated, FindByTriggerID serves misses from the in-memory triggerIndex
// under the HistoryLog single-writer contract. If cold-start hydration fails
// (for example because an older daily file is unreadable), FindByTriggerID
// falls back to a newest-first scan so readable newer files still resolve.
func (h *HistoryLog) FindByTriggerID(triggerID string) (model.HistoryMessage, bool, error) {
	want := strings.TrimSpace(triggerID)
	if want == "" {
		return model.HistoryMessage{}, false, nil
	}

	h.mu.RLock()
	if !h.triggerIndexLoaded {
		h.mu.RUnlock()
		if err := h.ensureTriggerIndexLoaded(); err != nil {
			h.mu.RLock()
			defer h.mu.RUnlock()
			return h.findByTriggerIDScanLocked(want)
		}
		h.mu.RLock()
	}
	defer h.mu.RUnlock()

	entry, ok := h.triggerIndex[want]
	if !ok {
		return model.HistoryMessage{}, false, nil
	}

	msgs, err := h.readDayFile(filepath.Join(h.dir, entry.date+".md"))
	if err != nil {
		return model.HistoryMessage{}, false, err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].ID == entry.msgID && strings.TrimSpace(msgs[i].TriggerID) == want {
			return msgs[i], true, nil
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.TrimSpace(msgs[i].TriggerID) == want {
			return msgs[i], true, nil
		}
	}
	return model.HistoryMessage{}, false, nil
}

func (h *HistoryLog) findByTriggerIDScanLocked(want string) (model.HistoryMessage, bool, error) {
	files, err := h.listDayFiles(false) // newest first
	if err != nil {
		return model.HistoryMessage{}, false, err
	}
	for _, df := range files {
		msgs, err := h.readDayFile(df.path)
		if err != nil {
			return model.HistoryMessage{}, false, err
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if strings.TrimSpace(msgs[i].TriggerID) == want {
				return msgs[i], true, nil
			}
		}
	}
	return model.HistoryMessage{}, false, nil
}

func setTriggerIndexEntry(idx map[string]triggerIndexEntry, triggerID, dateStr, msgID string) {
	if prev, exists := idx[triggerID]; !exists || dateStr >= prev.date {
		idx[triggerID] = triggerIndexEntry{date: dateStr, msgID: msgID}
	}
}

func (h *HistoryLog) ensureTriggerIndexLoaded() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.triggerIndexLoaded {
		return nil
	}
	idx, err := h.buildTriggerIndexLocked()
	if err != nil {
		return err
	}
	h.triggerIndex = idx
	h.triggerIndexLoaded = true
	return nil
}

func (h *HistoryLog) buildTriggerIndexLocked() (map[string]triggerIndexEntry, error) {
	files, err := h.listDayFiles(false) // newest first; setTriggerIndexEntry preserves newest file date and latest within-file entry
	if err != nil {
		return nil, err
	}
	idx := make(map[string]triggerIndexEntry)
	for _, df := range files {
		if err := scanDayFileTriggers(df.date, df.path, idx); err != nil {
			return nil, err
		}
	}
	return idx, nil
}

func scanDayFileTriggers(dateStr, path string, idx map[string]triggerIndexEntry) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("storage: read history file %q: %w", path, err)
	}
	defer f.Close()

	var currentMsgID string
	inHeaderMeta := false
	hasSegment, hasSummary, hasMeta := false, false, false

	processLine := func(line []byte) {
		if bytes.HasPrefix(line, msgHeaderPrefix) {
			if m := msgHeaderRegex.FindSubmatch(line); m != nil {
				currentMsgID = string(m[1])
				inHeaderMeta = true
				hasSegment, hasSummary, hasMeta = false, false, false
				return
			}
		}
		if !inHeaderMeta {
			return
		}
		switch {
		case !hasSegment && len(line) >= len(segmentCommentPrefix)+len(commentSuffix) &&
			bytes.HasPrefix(line, segmentCommentPrefix) && bytes.HasSuffix(line, commentSuffix):
			if len(line) > len(segmentCommentPrefix)+len(commentSuffix) {
				hasSegment = true
			}
		case !hasSummary && len(line) >= len(summaryCommentPrefix)+len(commentSuffix) &&
			bytes.HasPrefix(line, summaryCommentPrefix) && bytes.HasSuffix(line, commentSuffix):
			if len(line) > len(summaryCommentPrefix)+len(commentSuffix) {
				hasSummary = true
			}
		case !hasMeta && len(line) >= len(metaCommentPrefix)+len(commentSuffix) &&
			bytes.HasPrefix(line, metaCommentPrefix) && bytes.HasSuffix(line, commentSuffix):
			hasMeta = true
			rawJSON := line[len(metaCommentPrefix) : len(line)-len(commentSuffix)]
			var parsed triggerMetaOnly
			if err := json.Unmarshal(rawJSON, &parsed); err == nil {
				if tid := strings.TrimSpace(parsed.TriggerID); tid != "" {
					setTriggerIndexEntry(idx, tid, dateStr, currentMsgID)
				}
			}
		default:
			inHeaderMeta = false
		}
	}

	buf := make([]byte, 32*1024)
	start, end := 0, 0
	eof := false
	skipNextLF := false

	refill := func() error {
		if start > 0 {
			copy(buf, buf[start:end])
			end -= start
			start = 0
		}
		if end == len(buf) || eof {
			return nil
		}
		for end < len(buf) {
			n, rerr := f.Read(buf[end:])
			end += n
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					eof = true
					return nil
				}
				return fmt.Errorf("storage: read history file %q: %w", path, rerr)
			}
			if n > 0 {
				return nil
			}
		}
		return nil
	}

	findLineEnd := func(b []byte) int {
		nl := bytes.IndexByte(b, '\n')
		cr := bytes.IndexByte(b, '\r')
		if nl < 0 {
			return cr
		}
		if cr < 0 || nl < cr {
			return nl
		}
		return cr
	}

	for {
		if skipNextLF {
			if start == end {
				if err := refill(); err != nil {
					return err
				}
			}
			if start < end && buf[start] == '\n' {
				start++
			}
			skipNextLF = false
		}

		if start == end {
			if eof {
				break
			}
			if err := refill(); err != nil {
				return err
			}
			if start == end {
				break
			}
		}

		if idxEnd := findLineEnd(buf[start:end]); idxEnd >= 0 {
			line := buf[start : start+idxEnd]
			sep := buf[start+idxEnd]
			start += idxEnd + 1
			if sep == '\r' {
				if start < end {
					if buf[start] == '\n' {
						start++
					}
				} else {
					skipNextLF = true
				}
			}
			processLine(line)
			continue
		}

		if !eof && (start > 0 || end < len(buf)) {
			if err := refill(); err != nil {
				return err
			}
			continue
		}
		if eof {
			processLine(buf[start:end])
			break
		}

		// Single line exceeds len(buf) (32 KiB). Assemble full line only when
		// it can be a message header or header metadata comment.
		needFull := inHeaderMeta || bytes.HasPrefix(buf[start:end], msgHeaderPrefix)
		var full []byte
		if needFull {
			full = make([]byte, end-start)
			copy(full, buf[start:end])
		}
		start, end = 0, 0

		for {
			if err := refill(); err != nil {
				return err
			}
			if start == end {
				if needFull {
					processLine(full)
				} else {
					inHeaderMeta = false
				}
				return nil
			}
			if idxEnd := findLineEnd(buf[start:end]); idxEnd >= 0 {
				if needFull {
					full = append(full, buf[start:start+idxEnd]...)
				}
				sep := buf[start+idxEnd]
				start += idxEnd + 1
				if sep == '\r' {
					if start < end {
						if buf[start] == '\n' {
							start++
						}
					} else {
						skipNextLF = true
					}
				}
				if needFull {
					processLine(full)
				} else {
					inHeaderMeta = false
				}
				break
			}
			if needFull {
				full = append(full, buf[start:end]...)
			}
			start, end = 0, 0
		}
	}
	return nil
}

// GetByID locates the daily Markdown file for msgID (YYYY-MM-DD#NNN) or per-segment
// Markdown file (<segment-id>#NNN) and returns the exact parsed HistoryMessage if present.
func (h *HistoryLog) GetByID(msgID string) (model.HistoryMessage, bool, error) {
	dateStr, _, ok := parseMsgID(msgID)
	if !ok {
		if h.segDocs != nil {
			return h.segDocs.GetMessageByID(msgID)
		}
		return model.HistoryMessage{}, false, nil
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	msgs, err := h.readDayFile(filepath.Join(h.dir, dateStr+".md"))
	if err != nil {
		return model.HistoryMessage{}, false, err
	}
	for _, m := range msgs {
		if m.ID == msgID {
			return m, true, nil
		}
	}
	return model.HistoryMessage{}, false, nil
}

// VerifyMasterMessage enforces D41 provenance verification: the message must
// exist in the history log and have Speaker == model.SpeakerMaster.
func (h *HistoryLog) VerifyMasterMessage(msgID string) (model.HistoryMessage, error) {
	msg, found, err := h.GetByID(msgID)
	if err != nil {
		return model.HistoryMessage{}, err
	}
	if !found || strings.TrimSpace(msg.OwnerWords()) == "" {
		return model.HistoryMessage{}, ErrInvalidSourceMessage
	}
	return msg, nil
}

// Recent returns up to limit most recent messages across daily files in
// chronological order (oldest to newest).
func (h *HistoryLog) Recent(limit int) ([]model.HistoryMessage, error) {
	if limit <= 0 {
		return []model.HistoryMessage{}, nil
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	files, err := h.listDayFiles(false) // newest first
	if err != nil {
		return nil, err
	}

	// Collect chunks from newest day backward, then assemble oldest -> newest.
	var chunks [][]model.HistoryMessage
	total := 0
	for _, df := range files {
		msgs, err := h.readDayFile(df.path)
		if err != nil {
			return nil, err
		}
		if len(msgs) == 0 {
			continue
		}
		need := limit - total
		if len(msgs) > need {
			msgs = msgs[len(msgs)-need:]
		}
		chunks = append(chunks, msgs)
		total += len(msgs)
		if total >= limit {
			break
		}
	}

	out := make([]model.HistoryMessage, 0, total)
	for i := len(chunks) - 1; i >= 0; i-- {
		out = append(out, chunks[i]...)
	}
	return out, nil
}

// Since returns messages strictly after afterMsgID in chronological order
// (oldest to newest). If afterMsgID is empty, messages are returned from the
// beginning. A positive limit caps the number of returned messages.
func (h *HistoryLog) Since(afterMsgID string, limit int) ([]model.HistoryMessage, error) {
	var afterDate string
	var afterSeq int
	if afterMsgID != "" {
		var ok bool
		afterDate, afterSeq, ok = parseMsgID(afterMsgID)
		if !ok {
			return nil, fmt.Errorf("storage: invalid afterMsgID %q", afterMsgID)
		}
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	files, err := h.listDayFiles(true) // oldest first
	if err != nil {
		return nil, err
	}

	var out []model.HistoryMessage
	for _, df := range files {
		if afterDate != "" && df.date < afterDate {
			continue
		}
		msgs, err := h.readDayFile(df.path)
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			if afterDate != "" {
				mDate, mSeq, ok := parseMsgID(m.ID)
				if !ok {
					continue
				}
				if mDate < afterDate || (mDate == afterDate && mSeq <= afterSeq) {
					continue
				}
			}
			out = append(out, m)
			if limit > 0 && len(out) >= limit {
				return out, nil
			}
		}
	}
	if out == nil {
		return []model.HistoryMessage{}, nil
	}
	return out, nil
}

// Search performs a case-insensitive substring search across all daily history
// files from newest to oldest, returning up to limit hits.
func (h *HistoryLog) Search(query string, limit int) ([]model.HistorySearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []model.HistorySearchHit{}, nil
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	files, err := h.listDayFiles(false) // newest first
	if err != nil {
		return nil, err
	}

	var hits []model.HistorySearchHit
	for _, df := range files {
		msgs, err := h.readDayFile(df.path)
		if err != nil {
			return nil, err
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			snippet, matched := matchSnippet(m.Text, q)
			if !matched {
				continue
			}
			hits = append(hits, model.HistorySearchHit{
				MsgID:     m.ID,
				Date:      df.date,
				Timestamp: m.Timestamp,
				Speaker:   m.Speaker,
				Text:      m.Text,
				Snippet:   snippet,
			})
			if limit > 0 && len(hits) >= limit {
				return hits, nil
			}
		}
	}
	if hits == nil {
		return []model.HistorySearchHit{}, nil
	}
	return hits, nil
}

func (h *HistoryLog) scanMaxSeqForDate(dateStr string) (int, error) {
	msgs, err := h.readDayFile(filepath.Join(h.dir, dateStr+".md"))
	if err != nil {
		return 0, err
	}
	maxSeq := 0
	for _, m := range msgs {
		if d, seq, ok := parseMsgID(m.ID); ok && d == dateStr && seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq, nil
}

func (h *HistoryLog) listDayFiles(ascending bool) ([]dayFile, error) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return nil, fmt.Errorf("storage: read history dir %q: %w", h.dir, err)
	}
	var files []dayFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := dayFileRegex.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		files = append(files, dayFile{
			date: m[1],
			path: filepath.Join(h.dir, e.Name()),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		if ascending {
			return files[i].date < files[j].date
		}
		return files[i].date > files[j].date
	})
	return files, nil
}

func (h *HistoryLog) readDayFile(path string) ([]model.HistoryMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("storage: read history file %q: %w", path, err)
	}
	return parseHistoryMarkdown(string(raw))
}

func parseHistoryMarkdown(content string) ([]model.HistoryMessage, error) {
	norm := normalizeNewlines(content)
	if norm == "" {
		return nil, nil
	}

	trimmed := strings.TrimSuffix(norm, "\n")
	lines := strings.Split(trimmed, "\n")

	type headerPos struct {
		lineIdx int
		msgID   string
		ts      time.Time
		speaker model.Speaker
	}

	var headers []headerPos
	for i, line := range lines {
		m := msgHeaderRegex.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, m[2])
		if err != nil {
			return nil, fmt.Errorf("storage: parse timestamp %q in %s: %w", m[2], m[1], err)
		}
		headers = append(headers, headerPos{
			lineIdx: i,
			msgID:   m[1],
			ts:      ts,
			speaker: model.Speaker(m[3]),
		})
	}

	if len(headers) == 0 {
		return nil, nil
	}

	msgs := make([]model.HistoryMessage, 0, len(headers))
	for i, hdr := range headers {
		endIdx := len(lines)
		if i+1 < len(headers) {
			endIdx = headers[i+1].lineIdx
		}

		cursor := hdr.lineIdx + 1
		var segID, summary string
		var meta historyMeta
		hasMeta := false
		for cursor < endIdx {
			line := lines[cursor]
			if segID == "" {
				if sm := segmentCommentRegex.FindStringSubmatch(line); sm != nil {
					segID = sm[1]
					cursor++
					continue
				}
			}
			if summary == "" {
				if sm := summaryCommentRegex.FindStringSubmatch(line); sm != nil {
					summary = sm[1]
					cursor++
					continue
				}
			}
			if !hasMeta {
				if sm := metaCommentRegex.FindStringSubmatch(line); sm != nil {
					var parsed historyMeta
					if err := json.Unmarshal([]byte(sm[1]), &parsed); err == nil {
						meta = parsed
					}
					hasMeta = true
					cursor++
					continue
				}
			}
			break
		}

		bodyLines := make([]string, len(lines[cursor:endIdx]))
		copy(bodyLines, lines[cursor:endIdx])
		if len(bodyLines) > 0 && bodyLines[len(bodyLines)-1] == "" {
			bodyLines = bodyLines[:len(bodyLines)-1]
		}
		for idx, bl := range bodyLines {
			if strings.HasPrefix(bl, zeroWidthEscape+"## [msg:") {
				bodyLines[idx] = strings.TrimPrefix(bl, zeroWidthEscape)
			}
		}

		msgs = append(msgs, model.HistoryMessage{
			ID:             hdr.msgID,
			Timestamp:      hdr.ts,
			Speaker:        hdr.speaker,
			Text:           strings.Join(bodyLines, "\n"),
			ResultSummary:  summary,
			SegmentID:      segID,
			Kind:           meta.Kind,
			Thought:        meta.Thought,
			ThoughtSeconds: meta.ThoughtSeconds,
			Tools:          meta.Tools,
			ReminderID:     meta.ReminderID,
			TriggerID:      meta.TriggerID,
			RotationReason: meta.RotationReason,
			ReplyToMsgID:   meta.ReplyToMsgID,
			OwnerSpan:      meta.OwnerSpan,
		})
	}
	return msgs, nil
}

func parseMsgID(msgID string) (string, int, bool) {
	m := msgIDRegex.FindStringSubmatch(strings.TrimSpace(msgID))
	if m == nil {
		return "", 0, false
	}
	seq, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], seq, true
}

func normalizeNewlines(s string) string {
	return model.NormalizeMessageLines(s)
}

func sanitizeCommentValue(s string) string {
	s = normalizeNewlines(s)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "-->", "->")
	return strings.TrimSpace(s)
}

func escapeBodyHeaders(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "## [msg:") {
			lines[i] = zeroWidthEscape + line
		}
	}
	return strings.Join(lines, "\n")
}

func matchSnippet(text, query string) (string, bool) {
	hay := []rune(normalizeNewlines(text))
	needle := []rune(normalizeNewlines(query))
	if len(needle) == 0 || len(hay) < len(needle) {
		return "", false
	}

	matchIdx := -1
	for i := 0; i <= len(hay)-len(needle); i++ {
		matched := true
		for j := 0; j < len(needle); j++ {
			if unicode.ToLower(hay[i+j]) != unicode.ToLower(needle[j]) {
				matched = false
				break
			}
		}
		if matched {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		return "", false
	}

	const contextBefore = 30
	const contextAfter = 70
	start := matchIdx - contextBefore
	if start < 0 {
		start = 0
	}
	end := matchIdx + len(needle) + contextAfter
	if end > len(hay) {
		end = len(hay)
	}

	excerpt := make([]rune, end-start)
	for i, r := range hay[start:end] {
		if r == '\n' || r == '\t' {
			excerpt[i] = ' '
		} else {
			excerpt[i] = r
		}
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("...")
	}
	b.WriteString(string(excerpt))
	if end < len(hay) {
		b.WriteString("...")
	}
	return b.String(), true
}
