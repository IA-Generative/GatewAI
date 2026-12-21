package service

import "testing"

type fakeResolver map[string][]string

func (f fakeResolver) Pods(memberURL string) []string { return f[memberURL] }

func affinityDef(members ...string) *Def {
	d := &Def{RoutingLogic: "prefix_affinity"}
	for _, m := range members {
		d.Backends = append(d.Backends, Backend{URL: m, Weight: 1})
	}
	return d
}

func TestAffinityRouter_FallsBackWhenNoPods(t *testing.T) {
	// Two member Services, discovery returns nothing: must fall back to the
	// member Service URLs via weighted ordering, not run HRW across Services.
	r := NewAffinityRouter(fakeResolver{}, NewInFlightTracker())
	def := affinityDef("http://svc-a.ns.svc", "http://svc-b.ns.svc")

	got := r.Order(def, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if len(got) != 2 {
		t.Fatalf("want 2 backends, got %d", len(got))
	}
	for _, b := range got {
		if b.URL != "http://svc-a.ns.svc" && b.URL != "http://svc-b.ns.svc" {
			t.Fatalf("expected a member Service URL, got pod-like %q", b.URL)
		}
	}
	if r.Affinity(def) {
		t.Fatal("Affinity should be false when discovery yields no pods")
	}
}

func TestAffinityRouter_ExpandsToPods(t *testing.T) {
	r := NewAffinityRouter(fakeResolver{
		"http://svc-a.ns.svc": {"http://10.0.0.1:8000", "http://10.0.0.2:8000", "http://10.0.0.3:8000"},
	}, NewInFlightTracker())
	def := affinityDef("http://svc-a.ns.svc")

	if !r.Affinity(def) {
		t.Fatal("Affinity should be true with ≥2 discovered pods")
	}
	got := r.Order(def, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if len(got) != 3 {
		t.Fatalf("want 3 pod backends, got %d", len(got))
	}
	for _, b := range got {
		if b.URL == "http://svc-a.ns.svc" {
			t.Fatalf("expected pod URL, got Service URL %q", b.URL)
		}
	}
}

func TestAffinityRouter_NilAndWeightedPassthrough(t *testing.T) {
	var nilRouter *AffinityRouter
	def := &Def{Backends: []Backend{{URL: "http://a", Weight: 1}}}
	if got := nilRouter.Order(def, nil); len(got) != 1 {
		t.Fatalf("nil router must pass through, got %d", len(got))
	}

	r := NewAffinityRouter(fakeResolver{"x": {"http://p1", "http://p2"}}, nil)
	weighted := &Def{RoutingLogic: "", Backends: []Backend{{URL: "http://a", Weight: 1}}}
	if r.Affinity(weighted) {
		t.Fatal("non-affinity pool must not be prefix-routed")
	}
}
