package service

import (
	"fmt"
	"testing"
)

type fakeLoad map[string]int

func (f fakeLoad) InFlight(url string) int { return f[url] }

func testBackends(n int) []Backend {
	out := make([]Backend, n)
	for i := range out {
		out[i] = Backend{URL: fmt.Sprintf("http://10.0.0.%d:8000", i+1), Weight: 1}
	}
	return out
}

func urls(bs []Backend) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.URL
	}
	return out
}

func TestOrderByAffinityDeterministic(t *testing.T) {
	bs := testBackends(5)
	first := urls(OrderByAffinity(bs, "prompt-a", nil, 2))
	for i := 0; i < 20; i++ {
		got := urls(OrderByAffinity(bs, "prompt-a", nil, 2))
		for j := range got {
			if got[j] != first[j] {
				t.Fatalf("order changed on call %d: %v vs %v", i, got, first)
			}
		}
	}
}

func TestOrderByAffinityDistributes(t *testing.T) {
	bs := testBackends(4)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		seen[OrderByAffinity(bs, fmt.Sprintf("key-%d", i), nil, 1)[0].URL] = true
	}
	if len(seen) < 2 {
		t.Fatalf("all keys mapped to one backend: %v", seen)
	}
}

func TestOrderByAffinityFallback(t *testing.T) {
	tests := []struct {
		name string
		bs   []Backend
		key  string
	}{
		{"empty key", testBackends(3), ""},
		{"single backend", testBackends(1), "k"},
		{"no backends", nil, "k"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := urls(OrderByAffinity(tt.bs, tt.key, nil, 2))
			want := urls(OrderedBackends(tt.bs))
			if len(got) != len(want) {
				t.Fatalf("got %v want %v", got, want)
			}
			if tt.name == "empty key" {
				return // weighted order is randomized; only length is stable
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("got %v want %v", got, want)
				}
			}
		})
	}
}

func TestOrderByAffinityLoadRelief(t *testing.T) {
	bs := testBackends(4)
	base := urls(OrderByAffinity(bs, "hot", nil, 2))

	load := fakeLoad{base[0]: 100}
	got := urls(OrderByAffinity(bs, "hot", load, 2))
	if got[0] != base[1] || got[1] != base[0] {
		t.Fatalf("expected 2nd-ranked promoted: base=%v got=%v", base, got)
	}

	got = urls(OrderByAffinity(bs, "hot", load, 1))
	if got[0] != base[0] {
		t.Fatalf("spread=1 must stay strict: base=%v got=%v", base, got)
	}
}
