package llmproxy

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"gatewai/gateway/internal/auth"
	"gatewai/gateway/internal/authz"
	"gatewai/gateway/internal/config"
	"gatewai/gateway/internal/metrics"
)

// Saturation is one pool's latest engine-reported load.
type Saturation struct {
	KVPerc      float64 // 0-100, max across pods
	Waiting     int     // max capacity-waiting requests across pods
	PreemptRate float64 // preemptions/s summed across pods (observability only)
	At          time.Time
}

// SaturationView is the per-replica, in-memory per-pool saturation map. A pool
// with no (or a stale) entry has no signal and is never shed.
type SaturationView struct {
	mu     sync.RWMutex
	m      map[string]Saturation
	maxAge time.Duration
	now    func() time.Time
}

// NewSaturationView returns a view whose samples expire after maxAge (<=0 = never).
func NewSaturationView(maxAge time.Duration) *SaturationView {
	return &SaturationView{m: make(map[string]Saturation), maxAge: maxAge, now: time.Now}
}

func (v *SaturationView) Get(pool string) (Saturation, bool) {
	if v == nil {
		return Saturation{}, false
	}
	v.mu.RLock()
	s, ok := v.m[pool]
	v.mu.RUnlock()
	if !ok || (v.maxAge > 0 && v.now().Sub(s.At) > v.maxAge) {
		return Saturation{}, false
	}
	return s, true
}

func (v *SaturationView) Set(pool string, s Saturation) {
	if s.At.IsZero() {
		s.At = v.now()
	}
	v.mu.Lock()
	v.m[pool] = s
	v.mu.Unlock()
}

func (v *SaturationView) Delete(pool string) {
	v.mu.Lock()
	delete(v.m, pool)
	v.mu.Unlock()
}

type shedLevel int

const (
	shedNone shedLevel = iota
	shedDelay
	shedBlock
)

// LoadShedder decides whether a request is admitted, delayed or rejected based
// on its identity class and the target pool's saturation. A nil *LoadShedder
// admits everything.
type LoadShedder struct {
	view      *SaturationView
	global    config.LoadSheddingConfig
	pools     map[string]*config.LoadSheddingConfig
	pollEvery time.Duration
}

// NewLoadShedder builds a shedder from config. The view is shared with the
// collector and survives config reloads.
func NewLoadShedder(cfg *config.Config, view *SaturationView) *LoadShedder {
	pools := make(map[string]*config.LoadSheddingConfig)
	for name, p := range cfg.BackendPools {
		if p.LoadShedding != nil {
			pools[name] = p.LoadShedding
		}
	}
	return &LoadShedder{view: view, global: cfg.LoadShedding, pools: pools, pollEvery: 100 * time.Millisecond}
}

// For returns the effective config for a pool and whether shedding is on.
func (ls *LoadShedder) For(pool string) (*config.LoadSheddingConfig, bool) {
	if ls == nil || pool == "" {
		return nil, false
	}
	if p, ok := ls.pools[pool]; ok {
		return p, p.Enabled
	}
	return &ls.global, ls.global.Enabled
}

// Enabled reports whether any pool (or the global default) has shedding on.
func (ls *LoadShedder) Enabled() bool {
	if ls == nil {
		return false
	}
	if ls.global.Enabled {
		return true
	}
	for _, p := range ls.pools {
		if p.Enabled {
			return true
		}
	}
	return false
}

// Refresh returns the smallest enabled refresh interval (0 when disabled).
func (ls *LoadShedder) Refresh() time.Duration {
	if ls == nil {
		return 0
	}
	var min time.Duration
	consider := func(c config.LoadSheddingConfig) {
		if !c.Enabled {
			return
		}
		if d := c.RefreshDuration(); d > 0 && (min == 0 || d < min) {
			min = d
		}
	}
	consider(ls.global)
	for _, p := range ls.pools {
		consider(*p)
	}
	return min
}

// level classifies a sample for a class. Hard waiting trip counts as block.
func level(cfg *config.LoadSheddingConfig, c *config.LoadShedClass, s Saturation) shedLevel {
	if cfg.Signal.MaxWaiting > 0 && s.Waiting >= cfg.Signal.MaxWaiting {
		return shedBlock
	}
	if !cfg.Signal.KVCachePerc {
		return shedNone
	}
	switch {
	case s.KVPerc >= float64(c.BlockAt):
		return shedBlock
	case s.KVPerc >= float64(c.DelayAt):
		return shedDelay
	}
	return shedNone
}

// released reports whether a delayed request may proceed: no signal, or
// saturation fell release_margin below the class's delay_at.
func released(cfg *config.LoadSheddingConfig, c *config.LoadShedClass, s Saturation) bool {
	if cfg.Signal.MaxWaiting > 0 && s.Waiting >= cfg.Signal.MaxWaiting {
		return false
	}
	return s.KVPerc < float64(c.DelayAt-cfg.ReleaseMargin)
}

// Admit returns true when the request may proceed. On false the caller must
// reject with 503 and the returned Retry-After seconds. It blocks (bounded by
// delay_max and ctx) only for a delayed class.
func (ls *LoadShedder) Admit(ctx context.Context, pool string, p *auth.Principal) (ok bool, retryAfter int) {
	cfg, on := ls.For(pool)
	if !on {
		return true, 0
	}
	class := authz.ResolveClass(p, cfg.Classes)
	if class == nil {
		return true, 0
	}
	sat, has := ls.view.Get(pool)
	if !has {
		return true, 0
	}
	retry := int(math.Max(1, math.Ceil(cfg.RefreshDuration().Seconds())))
	switch level(cfg, class, sat) {
	case shedNone:
		return true, 0
	case shedBlock:
		metrics.LoadShedTotal.WithLabelValues(pool, class.Name, "blocked").Inc()
		return false, retry
	}

	metrics.LoadShedTotal.WithLabelValues(pool, class.Name, "delayed").Inc()
	timer := time.NewTimer(cfg.DelayMaxDuration())
	defer timer.Stop()
	tick := time.NewTicker(ls.pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, retry
		case <-timer.C:
			metrics.LoadShedTotal.WithLabelValues(pool, class.Name, "blocked").Inc()
			return false, retry
		case <-tick.C:
			cur, has := ls.view.Get(pool)
			if !has || released(cfg, class, cur) {
				return true, 0
			}
		}
	}
}

// admitLoad applies load shedding at an admission site, writing the 503 itself.
// Returns true when the request may continue.
func (h *Handler) admitLoad(w http.ResponseWriter, r *http.Request, poolName string) bool {
	if h.loadShedder == nil || poolName == "" {
		return true
	}
	p, _ := auth.FromContext(r.Context())
	ok, retry := h.loadShedder.Admit(r.Context(), poolName, p)
	if ok {
		return true
	}
	if r.Context().Err() != nil {
		slog.DebugContext(r.Context(), "load shed: request cancelled while delayed", "pool", poolName)
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeError(w, http.StatusServiceUnavailable, "backend overloaded, retry later")
	return false
}
