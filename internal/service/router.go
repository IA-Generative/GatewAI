package service

// PodResolver returns live pod URLs for a member Service URL, nil if unknown.
type PodResolver interface {
	Pods(memberURL string) []string
}

// AffinityRouter orders backends; a nil router is valid and always weighted.
type AffinityRouter struct {
	resolver PodResolver
	load     *InFlightTracker
}

func NewAffinityRouter(resolver PodResolver, load *InFlightTracker) *AffinityRouter {
	return &AffinityRouter{resolver: resolver, load: load}
}

func (ar *AffinityRouter) Order(def *Def, body []byte) []Backend {
	if ar == nil || ar.resolver == nil || def.RoutingLogic != "prefix_affinity" {
		return OrderedBackends(def.Backends)
	}
	candidates, expanded := ar.expand(def)
	if !expanded || len(candidates) < 2 {
		return OrderedBackends(def.Backends)
	}
	mode, depth, spread := "", 0, 0
	if def.PrefixAffinity != nil {
		mode, depth, spread = def.PrefixAffinity.Key, def.PrefixAffinity.Depth, def.PrefixAffinity.Spread
	}
	key := PrefixKey(body, mode, depth)
	return OrderByAffinity(candidates, key, ar.load, spread)
}

func (ar *AffinityRouter) Acquire(url string) func() {
	if ar == nil || ar.load == nil {
		return func() {}
	}
	return ar.load.Acquire(url)
}

func (ar *AffinityRouter) Affinity(def *Def) bool {
	if ar == nil || ar.resolver == nil || def.RoutingLogic != "prefix_affinity" {
		return false
	}
	c, expanded := ar.expand(def)
	return expanded && len(c) >= 2
}

// expand clones each member per pod; a member with no pods stays as its Service URL.
func (ar *AffinityRouter) expand(def *Def) (out []Backend, expanded bool) {
	for _, m := range def.Backends {
		pods := ar.resolver.Pods(m.URL)
		if len(pods) == 0 {
			out = append(out, m)
			continue
		}
		expanded = true
		for _, p := range pods {
			c := m
			c.URL = p
			if c.Weight == 0 {
				c.Weight = 1
			}
			out = append(out, c)
		}
	}
	return out, expanded
}
