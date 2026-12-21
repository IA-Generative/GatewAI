package service

import "sync"

// InFlightTracker counts this replica's in-flight requests per backend URL.
type InFlightTracker struct {
	mu sync.Mutex
	n  map[string]int
}

func NewInFlightTracker() *InFlightTracker {
	return &InFlightTracker{n: make(map[string]int)}
}

func (t *InFlightTracker) InFlight(url string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.n[url]
}

// Acquire returns an idempotent release func.
func (t *InFlightTracker) Acquire(url string) func() {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	t.n[url]++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.n[url] > 0 {
				t.n[url]--
			}
			if t.n[url] == 0 {
				delete(t.n, url)
			}
			t.mu.Unlock()
		})
	}
}
