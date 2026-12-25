package core

import (
	"fmt"
	"testing"

	"dorothy/internal/model"
)

func TestSearchManagedOperationsPaging(t *testing.T) {
	var ops []model.CapabilityOperationStatus
	for i := range 43 {
		ops = append(ops, model.CapabilityOperationStatus{Address: fmt.Sprintf("git/action-%d", i), ToolName: "read_PR", Summary: "读取进度"})
	}
	var offset int
	for _, want := range []int{20, 20, 3} {
		page := searchManagedOperations(ops, "Git PR 进度", offset)
		if len(page.Operations) != want || page.Operations[0].Address != ops[offset].Address {
			t.Fatal(offset, page)
		}
		offset = page.NextOffset
	}
	if offset != 0 {
		t.Fatal("expected last page")
	}
	if len(searchManagedOperations(ops, "absent", 0).Operations) != 0 {
		t.Fatal("unexpected match")
	}
}
