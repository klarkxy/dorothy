package core

import (
	"encoding/json"
	"sort"
	"strconv"

	"dorothy/internal/model"
)

// output_bytes counts its own digits, including at powers of ten.
func reflexOutputSize(base int) int {
	size := base + 1
	for {
		next := base + len(strconv.Itoa(size))
		if next == size {
			return size
		}
		size = next
	}
}

func enforceReflexOutputCap(res *model.TemporaryReflexResult, maxBytes int) {
	res.BudgetUsed.OutputBytes = 0
	raw, err := json.Marshal(res)
	if err != nil {
		return
	}
	size := reflexOutputSize(len(raw) - 1)
	if maxBytes <= 0 || size <= maxBytes {
		res.BudgetUsed.OutputBytes = size
		return
	}
	// Only status and budget fields change before trimming. Account for
	// their delta without encoding the entire oversized result a second time.
	before, _ := json.Marshal(res.BudgetUsed)
	base := len(raw) - 1 - len(before) - len(res.Status)
	res.BudgetUsed.BudgetExceeded = true
	if res.BudgetUsed.StopReason == "" {
		res.BudgetUsed.StopReason = "output_bytes_exceeded"
	}
	if res.Status == model.ReflexRunSucceeded {
		res.Status = model.ReflexRunIncomplete
	}

	// Keep the mandatory receipts even when they alone exceed the budget.
	// Measure each optional payload once and remove the largest first.
	type payload struct{ index, bytes int }
	var payloads []payload
	marker := map[string]any{"truncated": true, "reason": "output_bytes_exceeded"}
	encoded, _ := json.Marshal(marker)
	for i, step := range res.Steps {
		if step.Data != nil {
			body, _ := json.Marshal(step.Data) // already marshalled successfully above
			payloads = append(payloads, payload{i, len(body)})
		}
	}
	sort.SliceStable(payloads, func(i, j int) bool { return payloads[i].bytes > payloads[j].bytes })
	after, _ := json.Marshal(res.BudgetUsed)
	base += len(after) + len(res.Status)
	for _, p := range payloads {
		if reflexOutputSize(base) <= maxBytes {
			break
		}
		if p.bytes <= len(encoded) {
			break
		}
		res.Steps[p.index].Data = marker
		base -= p.bytes - len(encoded)
	}
	// If even the markers do not fit, omit data while preserving status,
	// coverage, write intent and the run-level truncation reason.
	for _, p := range payloads {
		if reflexOutputSize(base) <= maxBytes {
			break
		}
		res.Steps[p.index].Data = nil
		base -= min(p.bytes, len(encoded)) + len(`,"data":`)
	}
	res.BudgetUsed.OutputBytes = reflexOutputSize(base)
}
