package core

import "sync"

// Scratch belongs to one execution. Only compiled dependencies can read it.
// References in public receipts are independent of this temporary ownership.
type reflexScratch struct {
	mu      sync.Mutex
	readers map[string]int
	values  map[string]any
}

func newReflexScratch(steps []compiledReflexStep) *reflexScratch {
	s := &reflexScratch{readers: make(map[string]int), values: make(map[string]any)}
	for _, step := range steps {
		for _, dep := range step.deps {
			s.readers[dep]++
		}
	}
	return s
}

func (s *reflexScratch) store(id string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readers[id] > 0 {
		s.values[id] = value
	}
}

func (s *reflexScratch) load(id string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[id]
	return v, ok
}

// Failed, cancelled and skipped consumers also relinquish their inputs.
func (s *reflexScratch) release(deps []string) {
	if len(deps) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range deps {
		s.readers[id]--
		if s.readers[id] == 0 {
			delete(s.values, id)
		}
	}
}
