package core

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"dorothy/internal/model"
)

func TestReflexOutputPreservesSmallResultsAndCountsBytes(t *testing.T) {
	makeResult := func() model.TemporaryReflexResult {
		return model.TemporaryReflexResult{Status: model.ReflexRunSucceeded, Steps: []model.ReflexStepReceipt{
			{ID: "small", Data: "有用<&>", Status: model.ReflexStepSucceeded},
			{ID: "big", Data: strings.Repeat("界", 3000), Status: model.ReflexStepSucceeded, WriteIntentKey: "keep"},
		}}
	}
	full := makeResult()
	enforceReflexOutputCap(&full, 0)
	for _, limit := range []int{1, 500, 999, 1000, full.BudgetUsed.OutputBytes - 1, full.BudgetUsed.OutputBytes} {
		r := makeResult()
		enforceReflexOutputCap(&r, limit)
		wire, err := json.Marshal(r)
		if err != nil || len(wire) != r.BudgetUsed.OutputBytes {
			t.Fatalf("limit %d counted %d, encoded %d: %v", limit, r.BudgetUsed.OutputBytes, len(wire), err)
		}
		if limit >= 999 && len(wire) > limit {
			t.Fatalf("over budget %d: %d", limit, len(wire))
		}
		if r.Steps[1].WriteIntentKey != "keep" || r.Steps[1].Status != model.ReflexStepSucceeded {
			t.Fatal("lost evidence")
		}
		if limit >= 999 && r.Steps[0].Data != "有用<&>" {
			t.Fatal("discarded small result")
		}
		if r.BudgetUsed.BudgetExceeded != (limit < full.BudgetUsed.OutputBytes) {
			t.Fatalf("incorrect boundary at %d", limit)
		}
		if limit == 1 && (r.Steps[0].Data != nil || r.Steps[1].Data != nil) {
			t.Fatal("optional payload survived impossible limit")
		}
	}
}

func TestReadStageSerialAdmissionAndDependencyOrder(t *testing.T) {
	stage := make([]compiledReflexStep, 128)
	for i := range stage {
		stage[i].index = i
	}
	stage[1].depIdx = []int{0}
	receipts := make([]model.ReflexStepReceipt, len(stage))
	var mu sync.RWMutex
	var order []int
	new(Engine).executeReadStage(stage, 1, &mu, receipts, func(cs compiledReflexStep) model.ReflexStepReceipt {
		order = append(order, cs.index)
		return model.ReflexStepReceipt{ID: "done", Index: cs.index}
	})
	if len(order) != len(stage) || order[0] != 0 || order[1] != 2 || order[len(order)-1] != 1 {
		t.Fatal(order)
	}
	for i, r := range receipts {
		if r.ID != "done" || r.Index != i {
			t.Fatal(i, r)
		}
	}
}

func TestReflexScratchReleasesAfterLastReader(t *testing.T) {
	steps := make([]compiledReflexStep, 32)
	for i := range steps {
		steps[i].deps = []string{"shared"}
	}
	s := newReflexScratch(steps)
	s.store("shared", "value")
	s.store("leaf", "unused")
	if _, ok := s.load("leaf"); ok {
		t.Fatal("leaf retained")
	}
	var wg sync.WaitGroup
	for _, step := range steps {
		wg.Go(func() {
			defer s.release(step.deps)
			if v, ok := s.load("shared"); !ok || v != "value" {
				t.Error("shared value released early")
			}
		})
	}
	wg.Wait()
	if _, ok := s.load("shared"); ok {
		t.Fatal("retained after last consumer")
	}
}
