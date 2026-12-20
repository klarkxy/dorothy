package deepui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"dorothy/internal/model"
)

// MessageBlockKind classifies segments extracted from a Markdown assistant reply.
type MessageBlockKind string

const (
	MessageBlockText   MessageBlockKind = "text"
	MessageBlockDeepUI MessageBlockKind = "deepui"
)

// MessageBlock is either plain Markdown prose or one independently projected
// deepui card block. A failing or oversized deepui block degrades locally while
// leaving surrounding prose and sibling blocks intact (GV-01-2).
type MessageBlock struct {
	Kind          MessageBlockKind            `json:"kind"`
	Text          string                      `json:"text,omitempty"`
	BlockIndex    int                         `json:"block_index,omitempty"`
	BlockID       string                      `json:"block_id,omitempty"`
	SchemaVersion int                         `json:"schema_version,omitempty"`
	RawSource     string                      `json:"raw_source,omitempty"`
	Closed        bool                        `json:"closed,omitempty"`
	Layout        *model.NormalizedViewLayout `json:"layout,omitempty"`
}

// ExtractMessageBlocks splits a Markdown message into ordered prose and deepui
// blocks, projecting every deepui block independently. Trailing prose after a
// malformed, cyclic, unknown-version, or over-limit block is always preserved.
func ExtractMessageBlocks(markdown string, opts ProjectOptions) []MessageBlock {
	if markdown == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var blocks []MessageBlock
	var textBuf []string
	flushText := func() {
		if len(textBuf) == 0 {
			return
		}
		joined := strings.Join(textBuf, "\n")
		if strings.TrimSpace(joined) != "" {
			blocks = append(blocks, MessageBlock{
				Kind: MessageBlockText,
				Text: joined,
			})
		}
		textBuf = nil
	}

	deepIdx := 0
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		fenceChar, fenceLen, info, isFence := parseFenceOpen(trimmed)
		if !isFence {
			textBuf = append(textBuf, line)
			continue
		}
		lang, schemaVer, isDeepUI := parseDeepUIFenceInfo(info)
		if !isDeepUI {
			// Preserve non-deepui fenced blocks (e.g. ```go) as plain markdown text.
			textBuf = append(textBuf, line)
			for i+1 < len(lines) {
				i++
				textBuf = append(textBuf, lines[i])
				if isFenceClose(strings.TrimSpace(lines[i]), fenceChar, fenceLen) {
					break
				}
			}
			continue
		}
		_ = lang
		flushText()

		var bodyLines []string
		closed := false
		for i+1 < len(lines) {
			i++
			if isFenceClose(strings.TrimSpace(lines[i]), fenceChar, fenceLen) {
				closed = true
				break
			}
			bodyLines = append(bodyLines, lines[i])
		}
		rawSrc := strings.Join(bodyLines, "\n")
		blockOpts := opts
		if schemaVer != 0 {
			blockOpts.SchemaVersion = schemaVer
		}
		if !closed && !opts.AllowPartial {
			// Unclosed fence on a finalized message degrades locally.
			layout := degradedLayout(
				model.GeneratedViewSchemaVersion,
				"unclosed_deepui_fence",
				"",
				model.LayoutStats{SourceBytes: len(rawSrc)},
			)
			blocks = append(blocks, MessageBlock{
				Kind:          MessageBlockDeepUI,
				BlockIndex:    deepIdx,
				BlockID:       fmt.Sprintf("dv-%d", deepIdx),
				SchemaVersion: schemaVer,
				RawSource:     rawSrc,
				Closed:        false,
				Layout:        &layout,
			})
			deepIdx++
			continue
		}

		layout := Project(rawSrc, blockOpts)
		blocks = append(blocks, MessageBlock{
			Kind:          MessageBlockDeepUI,
			BlockIndex:    deepIdx,
			BlockID:       fmt.Sprintf("dv-%d", deepIdx),
			SchemaVersion: layout.SchemaVersion,
			RawSource:     rawSrc,
			Closed:        closed,
			Layout:        &layout,
		})
		deepIdx++
	}
	flushText()
	return blocks
}

func parseFenceOpen(trimmed string) (byte, int, string, bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	// Backtick info strings cannot contain backticks per CommonMark.
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func isFenceClose(trimmed string, fenceChar byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}

func parseDeepUIFenceInfo(info string) (string, int, bool) {
	fields := strings.Fields(info)
	if len(fields) == 0 {
		return "", 0, false
	}
	head := strings.ToLower(fields[0])
	if head == "deepui" {
		ver := 0
		if len(fields) > 1 {
			ver = parseSchemaVersionTag(fields[1])
		}
		return "deepui", ver, true
	}
	if strings.HasPrefix(head, "deepui@") || strings.HasPrefix(head, "deepui:") {
		tag := head[len("deepui")+1:]
		return "deepui", parseSchemaVersionTag(tag), true
	}
	return "", 0, false
}

func parseSchemaVersionTag(tag string) int {
	t := strings.TrimSpace(strings.ToLower(tag))
	t = strings.TrimPrefix(t, "v")
	t = strings.TrimPrefix(t, "schema=")
	t = strings.TrimPrefix(t, "version=")
	n, err := strconv.Atoi(t)
	if err != nil || n <= 0 {
		// Unrecognized explicit version tag -> force unsupported sentinel (-1) so it fails closed.
		return -1
	}
	return n
}

// ApplyLocalTableFilterAndSort filters and sorts rows of a projected table node
// purely in-memory in Go without executing any query or model call. Unknown
// cells are kept distinct from zero and sort deterministically after known values.
func ApplyLocalTableFilterAndSort(table *model.ProjectedNode, filterCol, filterValue, sortCol string, sortAsc bool) []model.ProjectedTableRow {
	if table == nil || table.Type != model.ProjectedNodeTable {
		return nil
	}
	colIndex := func(key string) int {
		if key == "" {
			return -1
		}
		for i, c := range table.Columns {
			if c.Key == key {
				return i
			}
		}
		return -1
	}

	fIdx := colIndex(strings.TrimSpace(filterCol))
	fVal := strings.TrimSpace(filterValue)
	filtered := make([]model.ProjectedTableRow, 0, len(table.Rows))
	for _, row := range table.Rows {
		if fIdx >= 0 && fVal != "" {
			if fIdx >= len(row.Cells) {
				continue
			}
			cell := row.Cells[fIdx]
			if cell.Unknown {
				if !strings.EqualFold(fVal, "unknown") && fVal != "未知" {
					continue
				}
			} else if !strings.EqualFold(strings.TrimSpace(cell.Value.Display), fVal) {
				continue
			}
		}
		filtered = append(filtered, row)
	}

	sIdx := colIndex(strings.TrimSpace(sortCol))
	if sIdx >= 0 {
		sort.SliceStable(filtered, func(i, j int) bool {
			var ci, cj model.ProjectedTableCell
			if sIdx < len(filtered[i].Cells) {
				ci = filtered[i].Cells[sIdx]
			} else {
				ci.Unknown = true
			}
			if sIdx < len(filtered[j].Cells) {
				cj = filtered[j].Cells[sIdx]
			} else {
				cj.Unknown = true
			}
			// Unknown values never impersonate zero; always sort after known values.
			if ci.Unknown != cj.Unknown {
				return !ci.Unknown
			}
			if ci.Unknown && cj.Unknown {
				return false
			}
			if ci.Value.Kind == model.ProjectedValNumber && cj.Value.Kind == model.ProjectedValNumber &&
				ci.Value.Num != nil && cj.Value.Num != nil {
				if *ci.Value.Num == *cj.Value.Num {
					return false
				}
				if sortAsc {
					return *ci.Value.Num < *cj.Value.Num
				}
				return *ci.Value.Num > *cj.Value.Num
			}
			di := ci.Value.Display
			dj := cj.Value.Display
			if di == dj {
				return false
			}
			if sortAsc {
				return di < dj
			}
			return di > dj
		})
	}
	return filtered
}
