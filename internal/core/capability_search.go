package core

import (
	"strings"

	"dorothy/internal/model"
)

type operationPage struct {
	Operations []model.CapabilityOperationStatus `json:"operations"`
	NextOffset int                               `json:"next_offset,omitempty"`
}

// Preserve the catalog's connection and configured operation order. Search
// only managed fields, without probing or invoking external processes.
func searchManagedOperations(ops []model.CapabilityOperationStatus, query string, offset int) operationPage {
	const pageSize = 20
	page := operationPage{Operations: make([]model.CapabilityOperationStatus, 0, min(pageSize, len(ops)))}
	words := strings.Fields(strings.ToLower(query))
	skipped := 0
nextOp:
	for _, op := range ops {
		text := strings.ToLower(op.Address + " " + op.ToolName + " " + op.Summary)
		for _, word := range words {
			if !strings.Contains(text, word) {
				continue nextOp
			}
		}
		if skipped < offset {
			skipped++
			continue
		}
		if len(page.Operations) == pageSize {
			page.NextOffset = skipped + pageSize
			break
		}
		page.Operations = append(page.Operations, op)
	}
	return page
}
