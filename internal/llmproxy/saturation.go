package llmproxy

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gatewai/gateway/internal/metrics"
)

const (
	metricKVCache     = "vllm:kv_cache_usage_perc"
	metricWaiting     = "vllm:num_requests_waiting"
	metricPreemptions = "vllm:num_preemptions_total"
	maxMetricsBody    = 8 << 20
)

// ScrapeTarget is one pod/backend whose /metrics is scraped.
type ScrapeTarget struct {
	URL     string
	Headers map[string]string
}

// PoolTarget groups a pool's scrape targets.
type PoolTarget struct {
	Pool    string
	Targets []ScrapeTarget
}

// podSample is one pod's parsed vLLM gauges.
type podSample struct {
	kvPerc      float64 // 0-100
	waiting     int
	preemptions float64
}

// parseVLLMMetrics extracts the vLLM saturation gauges from Prometheus text.
// ok is false when the KV-cache gauge is absent or malformed: no usable
// signal, so the pod (and, if all pods agree, the pool) is never shed.
func parseVLLMMetrics(r io.Reader) (podSample, bool) {
	var (
		s                  podSample
		haveKV             bool
		capWait, plainWait float64
		haveCap, havePlain bool
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, labels, val, ok := splitSample(line)
		if !ok {
			continue
		}
		switch name {
		case metricKVCache:
			if val < 0 || val > 1.0+1e-9 {
				continue
			}
			if p := val * 100; !haveKV || p > s.kvPerc {
				s.kvPerc = p
			}
			haveKV = true
		case metricWaiting:
			switch {
			case strings.Contains(labels, `reason="capacity"`):
				if !haveCap || val > capWait {
					capWait = val
				}
				haveCap = true
			case !strings.Contains(labels, "reason="):
				if !havePlain || val > plainWait {
					plainWait = val
				}
				havePlain = true
			}
		case metricPreemptions:
			s.preemptions += val
		}
	}
	if sc.Err() != nil || !haveKV {
		return podSample{}, false
	}
	switch {
	case haveCap:
		s.waiting = int(capWait)
	case havePlain:
		s.waiting = int(plainWait)
	}
	return s, true
}

// splitSample parses `name{labels} value [timestamp]`.
func splitSample(line string) (name, labels string, val float64, ok bool) {
	rest := line
	if i := strings.IndexByte(line, '{'); i >= 0 {
		j := strings.LastIndexByte(line, '}')
		if j < i {
			return "", "", 0, false
		}
		name, labels, rest = line[:i], line[i+1:j], line[j+1:]
	} else {
		i := strings.IndexAny(line, " \t")
		if i < 0 {
			return "", "", 0, false
		}
		name, rest = line[:i], line[i:]
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", "", 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v != v { // NaN
		return "", "", 0, false
	}
	return name, labels, v, true
}

// aggregate folds pod samples into one pool view (max across pods).
func aggregate(pods []podSample) (Saturation, bool) {
	if len(pods) == 0 {
		return Saturation{}, false
	}
	var out Saturation
	for _, p := range pods {
		if p.kvPerc > out.KVPerc {
			out.KVPerc = p.kvPerc
		}
		if p.waiting > out.Waiting {
			out.Waiting = p.waiting
		}
	}
	return out, true
}

type preemptState struct {
	count float64
	at    time.Time
}

// SaturationCollector scrapes vLLM /metrics for each pool into a SaturationView.
type SaturationCollector struct {
	view    *SaturationView
	client  *http.Client
	targets func() []PoolTarget
	prev    map[string]preemptState
}

func NewSaturationCollector(view *SaturationView, client *http.Client, targets func() []PoolTarget) *SaturationCollector {
	return &SaturationCollector{view: view, client: client, targets: targets, prev: make(map[string]preemptState)}
}

// Start runs the per-replica scrape loop until ctx is cancelled.
func (c *SaturationCollector) Start(ctx context.Context, interval time.Duration) {
	if c == nil || c.view == nil || interval <= 0 || c.targets == nil {
		return
	}
	go func() {
		c.Collect(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.Collect(ctx)
			}
		}
	}()
}

// Collect runs one scrape cycle over all pools.
func (c *SaturationCollector) Collect(ctx context.Context) {
	live := make(map[string]bool)
	for _, pt := range c.targets() {
		live[pt.Pool] = true
		c.collectPool(ctx, pt)
	}
	for pool := range c.snapshotPools() {
		if !live[pool] {
			c.clear(pool)
		}
	}
}

func (c *SaturationCollector) snapshotPools() map[string]struct{} {
	c.view.mu.RLock()
	defer c.view.mu.RUnlock()
	out := make(map[string]struct{}, len(c.view.m))
	for k := range c.view.m {
		out[k] = struct{}{}
	}
	return out
}

func (c *SaturationCollector) clear(pool string) {
	c.view.Delete(pool)
	metrics.BackendSaturation.DeleteLabelValues(pool, "kv_cache")
	metrics.BackendSaturation.DeleteLabelValues(pool, "waiting")
}

func (c *SaturationCollector) collectPool(ctx context.Context, pt PoolTarget) {
	samples := make([]podSample, len(pt.Targets))
	oks := make([]bool, len(pt.Targets))
	var wg sync.WaitGroup
	for i, t := range pt.Targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			samples[i], oks[i] = c.scrape(ctx, pt.Pool, t)
		}()
	}
	wg.Wait()

	var pods []podSample
	for i, ok := range oks {
		if ok {
			pods = append(pods, samples[i])
		}
	}
	sat, ok := aggregate(pods)
	if !ok {
		c.clear(pt.Pool)
		return
	}
	now := time.Now()
	sat.At = now
	sat.PreemptRate = c.preemptRate(pt, samples, oks, now)
	c.view.Set(pt.Pool, sat)
	metrics.BackendSaturation.WithLabelValues(pt.Pool, "kv_cache").Set(sat.KVPerc)
	metrics.BackendSaturation.WithLabelValues(pt.Pool, "waiting").Set(float64(sat.Waiting))
}

// preemptRate sums per-pod counter deltas; resets (restart) yield no negative.
func (c *SaturationCollector) preemptRate(pt PoolTarget, samples []podSample, oks []bool, now time.Time) float64 {
	var rate float64
	for i, ok := range oks {
		if !ok {
			continue
		}
		key := pt.Pool + "|" + pt.Targets[i].URL
		if p, seen := c.prev[key]; seen {
			if dt := now.Sub(p.at).Seconds(); dt > 0 && samples[i].preemptions >= p.count {
				rate += (samples[i].preemptions - p.count) / dt
			}
		}
		c.prev[key] = preemptState{count: samples[i].preemptions, at: now}
	}
	return rate
}

func (c *SaturationCollector) scrape(ctx context.Context, pool string, t ScrapeTarget) (podSample, bool) {
	url := strings.TrimSuffix(t.URL, "/") + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return podSample{}, false
	}
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		slog.DebugContext(ctx, "load shed: metrics scrape failed", "pool", pool, "url", t.URL, "error", err)
		return podSample{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		slog.DebugContext(ctx, "load shed: metrics scrape non-200", "pool", pool, "url", t.URL, "status", resp.StatusCode)
		return podSample{}, false
	}
	s, ok := parseVLLMMetrics(io.LimitReader(resp.Body, maxMetricsBody))
	if !ok {
		slog.DebugContext(ctx, "load shed: no vLLM saturation gauges", "pool", pool, "url", t.URL)
	}
	return s, ok
}
