package service

import (
	"hash/fnv"
	"sort"
)

// LoadView reports in-flight requests per backend URL; nil disables load relief.
type LoadView interface {
	InFlight(url string) int
}

// fnv, not maphash: replicas must rank a key identically.
func hrwScore(key, url string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(url))
	return h.Sum64()
}

// OrderByAffinity ranks backends by rendezvous hash of key, then promotes the
// least-loaded of the top `spread` to primary. Empty key or <2 backends falls
// back to weighted ordering.
func OrderByAffinity(backends []Backend, key string, load LoadView, spread int) []Backend {
	if len(backends) < 2 || key == "" {
		return OrderedBackends(backends)
	}

	ranked := make([]Backend, len(backends))
	copy(ranked, backends)
	scores := make(map[string]uint64, len(ranked))
	for _, b := range ranked {
		scores[b.URL] = hrwScore(key, b.URL)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		si, sj := scores[ranked[i].URL], scores[ranked[j].URL]
		if si != sj {
			return si > sj
		}
		return ranked[i].URL < ranked[j].URL
	})

	if spread <= 0 {
		spread = 2
	}
	if spread > len(ranked) {
		spread = len(ranked)
	}
	if load != nil && spread > 1 {
		head := ranked[:spread]
		sort.SliceStable(head, func(i, j int) bool {
			return load.InFlight(head[i].URL) < load.InFlight(head[j].URL)
		})
	}
	return ranked
}
