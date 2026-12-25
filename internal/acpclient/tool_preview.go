package acpclient

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

// Only the display/history copy is bounded. The harness owns the actual result.
const maxToolOutputBytes = 32 << 10

// Also handle images embedded in Markdown, resource links and text results.
var inlineImage = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+;base64,[a-z0-9+/=_-]+`)

func omitInlineImages(s string) string {
	if !strings.Contains(s, ":") || !inlineImage.MatchString(s) {
		return s
	}
	return inlineImage.ReplaceAllString(s, "[image]")
}

func previewToolOutput(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	const gap = "\n… [truncated] …\n"
	tail := len(s) - limit/4
	head := limit - limit/4 - len(gap)
	if head <= 0 {
		return truncateUTF8Bytes(s, limit)
	}
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + gap + s[tail:]
}

// Some harnesses mirror MCP image blocks in rawOutput alongside ACP content.
// Preserve adjacent text and numeric precision without modifying the wire data.
func withoutImageData(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte("image")) {
		return raw
	}
	if !bytes.Contains(raw, []byte(`"data"`)) &&
		!bytes.Contains(raw, []byte(`"blob"`)) &&
		!bytes.Contains(raw, []byte(`"base64"`)) {
		return raw
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&v) != nil || !stripImages(&v) {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return out
}

func stripImages(v *any) bool {
	changed := false
	switch x := (*v).(type) {
	case []any:
		for i := range x {
			if stripImages(&x[i]) {
				changed = true
			}
		}
	case map[string]any:
		mime, _ := x["mimeType"].(string)
		if x["type"] == "image" || strings.HasPrefix(mime, "image/") {
			for _, k := range []string{"data", "blob", "base64"} {
				if _, ok := x[k].(string); ok {
					x[k] = "[image]"
					changed = true
				}
			}
		}
		for k, item := range x {
			if stripImages(&item) {
				x[k] = item
				changed = true
			}
		}
	}
	return changed
}

func summarizeRawJSON(raw json.RawMessage, maxBytes int) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return ""
	}
	var strVal string
	if err := json.Unmarshal(trimmed, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return ""
		}
		return truncateUTF8Bytes(strVal, maxBytes)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err == nil {
		return truncateUTF8Bytes(compacted.String(), maxBytes)
	}
	return truncateUTF8Bytes(string(trimmed), maxBytes)
}

func summarizeToolContent(items []acp.ToolCallContent) string {
	if len(items) == 0 {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		switch {
		case item.Content != nil:
			block := item.Content.Content
			switch {
			case block.Text != nil && strings.TrimSpace(block.Text.Text) != "":
				parts = append(parts, strings.TrimSpace(block.Text.Text))
			case block.ResourceLink != nil:
				label := strings.TrimSpace(block.ResourceLink.Name)
				uri := strings.TrimSpace(block.ResourceLink.Uri)
				if label != "" && uri != "" {
					parts = append(parts, label+" ("+uri+")")
				} else if uri != "" {
					parts = append(parts, uri)
				} else if label != "" {
					parts = append(parts, label)
				}
			case block.Image != nil:
				if len(parts) == 0 || parts[len(parts)-1] != "[image]" {
					parts = append(parts, "[image]")
				}
			}
		case item.Diff != nil:
			if p := strings.TrimSpace(item.Diff.Path); p != "" {
				parts = append(parts, "diff: "+p)
			}
		case item.Terminal != nil:
			if tid := strings.TrimSpace(string(item.Terminal.TerminalId)); tid != "" {
				parts = append(parts, "terminal: "+tid)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n")
}

func extractToolOutput(rawOutput json.RawMessage, content []acp.ToolCallContent, maxBytes int) string {
	contentSummary := omitInlineImages(summarizeToolContent(content))
	rawSummary := omitInlineImages(summarizeRawJSON(withoutImageData(rawOutput), 0))
	switch {
	case contentSummary == "" || strings.Contains(rawSummary, contentSummary):
		return previewToolOutput(rawSummary, maxBytes)
	case rawSummary == "" || strings.Contains(contentSummary, rawSummary):
		return previewToolOutput(contentSummary, maxBytes)
	default:
		// Bound the temporary join. Either input may contribute to both
		// ends when the other is short. Cuts land inside the omitted middle.
		edges := func(s string) string {
			if maxBytes > 0 && len(s)/2 > maxBytes {
				return s[:maxBytes] + s[len(s)-maxBytes:]
			}
			return s
		}
		contentSummary, rawSummary = edges(contentSummary), edges(rawSummary)
		return previewToolOutput(contentSummary+"\n"+rawSummary, maxBytes)
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
