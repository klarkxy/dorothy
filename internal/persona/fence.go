package persona

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

// WrapExternalContent fences untrusted external text (web pages, tool output,
// external files/events) with a per-call cryptographically random 8-character
// lowercase hex nonce so injected closing tags cannot escape the boundary (D12, D41).
func WrapExternalContent(source, content string) string {
	var rawNonce [4]byte
	if _, err := rand.Read(rawNonce[:]); err != nil {
		// crypto/rand failure indicates a broken OS entropy source; panic rather
		// than falling back to a predictable fence nonce.
		panic(fmt.Sprintf("persona: crypto/rand failed: %v", err))
	}
	nonce := hex.EncodeToString(rawNonce[:])
	safeSource := sanitizeFenceAttr(source)
	return fmt.Sprintf(
		"<external-content-%s source=%q trust=\"untrusted\">\n%s\n</external-content-%s>",
		nonce,
		safeSource,
		content,
		nonce,
	)
}

func sanitizeFenceAttr(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '"' || r == '<' || r == '>':
			b.WriteByte('_')
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			continue
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "unknown"
	}
	return out
}
