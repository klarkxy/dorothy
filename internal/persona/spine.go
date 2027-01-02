package persona

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
)

const (
	// DefaultSpineMaxSegments is the default sliding-window count K of recent
	// sealed ancestor/merged handoffs injected into a fresh segment wakeup (D165).
	DefaultSpineMaxSegments = 6
	// DefaultSpineTokenBudget bounds total tokens consumed by the Summary Spine
	// sliding window so frequent rotations or passive forks never overflow context.
	DefaultSpineTokenBudget = 3200
)

// SummarySpineEntry represents one immutable sealed segment handoff in causal
// topological order along a branch's ancestor + merged DAG (D165).
type SummarySpineEntry struct {
	SegmentID        string
	Ref              string
	Role             model.SegmentRole
	Source           string // "model-cached" or "core-checkpoint"
	Summary          string
	SealedAt         time.Time
	MergedFrom       []string
	AgreementVersion int64
}

// SelectSummarySpineEntries selects up to maxSegments most recent entries from a
// causal-ordered slice that fit within maxTokens (trimming oldest first when over
// budget) while preserving causal chronological order in the returned slice (D165).
// Any entries dropped for budget are returned in omittedIDs for on-demand dorothy history lookup.
func SelectSummarySpineEntries(
	causalOrdered []SummarySpineEntry,
	maxSegments int,
	maxTokens int,
) (selected []SummarySpineEntry, omittedIDs []string) {
	if len(causalOrdered) == 0 {
		return nil, nil
	}
	if maxSegments <= 0 {
		maxSegments = DefaultSpineMaxSegments
	}
	if maxTokens <= 0 {
		maxTokens = DefaultSpineTokenBudget
	}

	// Walk newest -> oldest so the most recent sealed handoffs have highest priority.
	chosenRev := make([]SummarySpineEntry, 0, min(len(causalOrdered), maxSegments))
	usedTokens := 0
	for i := len(causalOrdered) - 1; i >= 0; i-- {
		e := causalOrdered[i]
		text := strings.TrimSpace(e.Summary)
		if text == "" {
			continue
		}
		tok := EstimateTokens(text) + 24
		if len(chosenRev) >= maxSegments || (len(chosenRev) > 0 && usedTokens+tok > maxTokens) {
			omittedIDs = append(omittedIDs, e.SegmentID)
			continue
		}
		if usedTokens+tok > maxTokens && len(chosenRev) == 0 {
			// Always keep at least the single newest sealed handoff, trimmed to fit budget.
			e.Summary = trimTextToTokenBudget(text, max(maxTokens-24, 64))
			tok = EstimateTokens(e.Summary) + 24
		}
		chosenRev = append(chosenRev, e)
		usedTokens += tok
	}

	// Reverse back to causal oldest -> newest order.
	slices.Reverse(chosenRev)
	slices.Reverse(omittedIDs)
	return chosenRev, omittedIDs
}

// SanitizeHandoffForRevokedAgreements filters or neutralizes lines inside an immutable
// sealed handoff summary that echo any revoked (inactive) master agreement so revoked rules
// NEVER silently reactivate through the D165 Summary Spine without mutating sealed .md files
// on disk (D162, V2-10, V2-66).
func SanitizeHandoffForRevokedAgreements(summary string, revoked []model.Agreement) string {
	clean := strings.TrimSpace(summary)
	if clean == "" || len(revoked) == 0 {
		return clean
	}

	needles := make([]string, 0, len(revoked)*3)
	for _, ag := range revoked {
		if ag.Active {
			continue
		}
		if t := strings.TrimSpace(ag.Text); len([]rune(t)) >= 4 {
			needles = append(needles, strings.ToLower(t))
		}
		if id := strings.ToLower(strings.TrimSpace(ag.ID)); id != "" {
			needles = append(needles, "["+id+"]", "agreement:"+id, "agreement "+id)
		}
	}
	if len(needles) == 0 {
		return clean
	}

	lines := strings.Split(clean, "\n")
	kept := make([]string, 0, len(lines))
	filteredAny := false
	for _, line := range lines {
		low := strings.ToLower(line)
		matched := false
		for _, needle := range needles {
			if strings.Contains(low, needle) {
				matched = true
				break
			}
		}
		if matched {
			filteredAny = true
			continue
		}
		kept = append(kept, line)
	}
	res := strings.TrimSpace(strings.Join(kept, "\n"))
	if filteredAny {
		if res == "" {
			return "[已过滤已撤回约定相关历史条目]"
		}
		return res + "\n[注：已按当前生效约定过滤该段交接中已撤回的旧规则]"
	}
	return res
}

func trimTextToTokenBudget(text string, maxTokens int) string {
	if maxTokens <= 0 || EstimateTokens(text) <= maxTokens {
		return text
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])) <= maxTokens {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo <= 0 {
		return ""
	}
	return strings.TrimSpace(string(runes[:lo])) + "…"
}

func writeSummarySpine(b *strings.Builder, spine []SummarySpineEntry, omittedIDs []string, revoked []model.Agreement) {
	for _, entry := range spine {
		sanitized := SanitizeHandoffForRevokedAgreements(entry.Summary, revoked)
		if sanitized == "" {
			continue
		}
		src := strings.TrimSpace(entry.Source)
		if src == "" {
			src = "core-checkpoint"
		}
		header := fmt.Sprintf("- [%s | %s", entry.SegmentID, src)
		if len(entry.MergedFrom) > 0 {
			header += " | merged:" + strings.Join(entry.MergedFrom, ",")
		}
		header += "]"
		b.WriteString(header)
		b.WriteByte('\n')
		for _, line := range strings.Split(sanitized, "\n") {
			b.WriteString("  ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	if len(omittedIDs) > 0 {
		fmt.Fprintf(b, "- [更早封存段已按预算裁剪，可按需用 dorothy history read --segment <id> 查阅：%s]\n", strings.Join(omittedIDs, ", "))
	}
}
