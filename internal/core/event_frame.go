package core

import (
	"fmt"
	"io"
)

// SSE joins data lines with a newline. Inserting that whitespace only after
// structural commas keeps each JSON string intact. Large reconnect snapshots
// can contain hundreds of tool previews and exceed a client's line buffer.
func writeEventFrame(w io.Writer, seq uint64, kind string, data []byte) error {
	const target = 1 << 20
	if len(data) < target {
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, kind, data)
		return err
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: ", seq, kind); err != nil {
		return err
	}
	start := 0
	quoted := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ',':
			if quoted || i-start < target {
				continue
			}
			if _, err := w.Write(data[start : i+1]); err != nil {
				return err
			}
			if _, err := io.WriteString(w, "\ndata: "); err != nil {
				return err
			}
			start = i + 1
		}
	}
	if _, err := w.Write(data[start:]); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n\n")
	return err
}
