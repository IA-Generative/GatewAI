package llmproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"gatewai/gateway/internal/auth"
	"gatewai/gateway/internal/cache"
	"gatewai/gateway/internal/config"
	"gatewai/gateway/internal/llmproxy/provider"
	"gatewai/gateway/internal/metrics"
)

const vllmSample = `# HELP vllm:kv_cache_usage_perc KV-cache usage.
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="m"} 0.82
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="m"} 9
vllm:num_requests_waiting{engine="0",model_name="m",reason="capacity"} 3
vllm:num_requests_waiting{engine="0",model_name="m",reason="deferred"} 7
vllm:num_preemptions_total{engine="0",model_name="m"} 12
`

func TestParseVLLMMetrics(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		ok       bool
		kv       float64
		waiting  int
		preempts float64
	}{
		{"valid, capacity series preferred", vllmSample, true, 82, 3, 12},
		{"plain gauge when no capacity series", "vllm:kv_cache_usage_perc 0.5\nvllm:num_requests_waiting 4\n", true, 50, 4, 0},
		{"kv only, waiting absent", "vllm:kv_cache_usage_perc 0.1\n", true, 10, 0, 0},
		{"missing kv gauge", "vllm:num_requests_waiting 4\n", false, 0, 0, 0},
		{"kv out of range", "vllm:kv_cache_usage_perc 7\n", false, 0, 0, 0},
		{"kv NaN", "vllm:kv_cache_usage_perc NaN\n", false, 0, 0, 0},
		{"garbage", "<html>not metrics</html>\n\x00\x01{{{", false, 0, 0, 0},
		{"empty", "", false, 0, 0, 0},
		{"max across engines", "vllm:kv_cache_usage_perc{engine=\"0\"} 0.2\nvllm:kv_cache_usage_perc{engine=\"1\"} 0.6\n", true, 60, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ok := parseVLLMMetrics(strings.NewReader(tt.in))
			if ok != tt.ok {
				t.Fatalf("ok=%v want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if int(s.kvPerc+0.5) != int(tt.kv) || s.waiting != tt.waiting || s.preemptions != tt.preempts {
				t.Errorf("got %+v want kv=%v waiting=%d preempt=%v", s, tt.kv, tt.waiting, tt.preempts)
			}
		})
	}
}

func TestAggregate_MaxAcrossPods(t *testing.T) {
	got, ok := aggregate([]podSample{{kvPerc: 30, waiting: 5}, {kvPerc: 90, waiting: 1}, {kvPerc: 60, waiting: 2}})
	if !ok || got.KVPerc != 90 || got.Waiting != 5 {
		t.Errorf("got %+v ok=%v", got, ok)
	}
	if _, ok := aggregate(nil); ok {
		t.Error("no pods must yield no signal")
	}
}

func TestSaturationCollector(t *testing.T) {
	vllm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, vllmSample) }))
	defer vllm.Close()
	hot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "vllm:kv_cache_usage_perc 0.95\n")
	}))
	defer hot.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "go_goroutines 4\n") }))
	defer plain.Close()
	notFound := httptest.NewServer(http.NotFoundHandler())
	notFound.Close() // scrape error
	var gotAuth atomic.Value
	authd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		io.WriteString(w, "vllm:kv_cache_usage_perc 0.4\n")
	}))
	defer authd.Close()

	view := NewSaturationView(0)
	targets := []PoolTarget{
		{Pool: "p-vllm", Targets: []ScrapeTarget{{URL: vllm.URL}, {URL: hot.URL}}},
		{Pool: "p-nonvllm", Targets: []ScrapeTarget{{URL: plain.URL}}},
		{Pool: "p-dead", Targets: []ScrapeTarget{{URL: notFound.URL}}},
		{Pool: "p-auth", Targets: []ScrapeTarget{{URL: authd.URL, Headers: map[string]string{"Authorization": "Bearer x"}}}},
	}
	c := NewSaturationCollector(view, &http.Client{Timeout: time.Second}, func() []PoolTarget { return targets })
	c.Collect(context.Background())

	if s, ok := view.Get("p-vllm"); !ok || int(s.KVPerc+0.5) != 95 || s.Waiting != 3 {
		t.Errorf("p-vllm: %+v ok=%v", s, ok)
	}
	for _, p := range []string{"p-nonvllm", "p-dead"} {
		if _, ok := view.Get(p); ok {
			t.Errorf("%s must have no signal", p)
		}
	}
	if _, ok := view.Get("p-auth"); !ok || gotAuth.Load() != "Bearer x" {
		t.Errorf("headers not forwarded: %v", gotAuth.Load())
	}
	if g := testutil.ToFloat64(metrics.BackendSaturation.WithLabelValues("p-vllm", "kv_cache")); int(g+0.5) != 95 {
		t.Errorf("gauge = %v", g)
	}

	// A pool that stops exposing a signal, or disappears, is dropped.
	targets = targets[:1]
	c.Collect(context.Background())
	if _, ok := view.Get("p-auth"); ok {
		t.Error("removed pool must be cleared")
	}
}

func TestSaturationView_Staleness(t *testing.T) {
	v := NewSaturationView(time.Second)
	now := time.Now()
	v.now = func() time.Time { return now }
	v.Set("p", Saturation{KVPerc: 99})
	if _, ok := v.Get("p"); !ok {
		t.Fatal("fresh sample expected")
	}
	v.now = func() time.Time { return now.Add(2 * time.Second) }
	if _, ok := v.Get("p"); ok {
		t.Error("stale sample must read as no signal")
	}
	var nilView *SaturationView
	if _, ok := nilView.Get("p"); ok {
		t.Error("nil view = no signal")
	}
}

func shedCfg() config.LoadSheddingConfig {
	return config.LoadSheddingConfig{
		Enabled:       true,
		Signal:        config.LoadShedSignal{KVCachePerc: true, MaxWaiting: 8},
		Refresh:       "3s",
		DelayMax:      "300ms",
		ReleaseMargin: 10,
		Classes: []config.LoadShedClass{
			{Name: "bulk", Match: config.PolicyMatch{Groups: []string{"free"}}, DelayAt: 70, BlockAt: 85},
			{Name: "std", Match: config.PolicyMatch{Groups: []string{"standard"}}, DelayAt: 85, BlockAt: 95},
		},
	}
}

func newShedder(cfg config.LoadSheddingConfig, view *SaturationView) *LoadShedder {
	ls := NewLoadShedder(&config.Config{LoadShedding: cfg}, view)
	ls.pollEvery = 5 * time.Millisecond
	return ls
}

func princ(groups ...string) *auth.Principal { return &auth.Principal{Groups: groups} }

func TestLevel_Boundaries(t *testing.T) {
	cfg := shedCfg()
	bulk := &cfg.Classes[0]
	tests := []struct {
		kv      float64
		waiting int
		want    shedLevel
	}{
		{0, 0, shedNone},
		{69.9, 0, shedNone},
		{70, 0, shedDelay},
		{84.9, 7, shedDelay},
		{85, 0, shedBlock},
		{100, 0, shedBlock},
		{10, 8, shedBlock}, // waiting hard trip overrides low kv
	}
	for _, tt := range tests {
		if got := level(&cfg, bulk, Saturation{KVPerc: tt.kv, Waiting: tt.waiting}); got != tt.want {
			t.Errorf("kv=%v waiting=%d: got %v want %v", tt.kv, tt.waiting, got, tt.want)
		}
	}
	cfg.Signal.KVCachePerc = false
	if got := level(&cfg, bulk, Saturation{KVPerc: 99}); got != shedNone {
		t.Errorf("kv disabled: got %v", got)
	}
}

func TestAdmit(t *testing.T) {
	view := NewSaturationView(0)
	ls := newShedder(shedCfg(), view)
	ctx := context.Background()

	view.Set("pool", Saturation{KVPerc: 99, Waiting: 50})
	if ok, _ := ls.Admit(ctx, "pool", princ("vip")); !ok {
		t.Error("unmatched identity is critical and must never be shed")
	}
	if ok, _ := ls.Admit(ctx, "pool", nil); !ok {
		t.Error("nil principal is critical")
	}
	if ok, ra := ls.Admit(ctx, "pool", princ("free")); ok || ra != 3 {
		t.Errorf("bulk at 99%%: ok=%v retryAfter=%d", ok, ra)
	}
	if ok, _ := ls.Admit(ctx, "other-pool-no-signal", princ("free")); !ok {
		t.Error("pool without a sample must not shed")
	}
	if ok, _ := ls.Admit(ctx, "", princ("free")); !ok {
		t.Error("request without a pool must not shed")
	}

	view.Set("pool", Saturation{KVPerc: 50})
	if ok, _ := ls.Admit(ctx, "pool", princ("free")); !ok {
		t.Error("below delay_at proceeds")
	}

	var nilLS *LoadShedder
	if ok, _ := nilLS.Admit(ctx, "pool", princ("free")); !ok {
		t.Error("nil shedder admits")
	}
}

func TestAdmit_DelayThenRelease(t *testing.T) {
	view := NewSaturationView(0)
	ls := newShedder(shedCfg(), view)
	view.Set("pool", Saturation{KVPerc: 75}) // delay zone for bulk
	before := testutil.ToFloat64(metrics.LoadShedTotal.WithLabelValues("pool", "bulk", "delayed"))
	go func() {
		time.Sleep(40 * time.Millisecond)
		view.Set("pool", Saturation{KVPerc: 59}) // < delay_at(70) - margin(10)
	}()
	if ok, _ := ls.Admit(context.Background(), "pool", princ("free")); !ok {
		t.Fatal("expected release once saturation fell below hysteresis threshold")
	}
	if d := testutil.ToFloat64(metrics.LoadShedTotal.WithLabelValues("pool", "bulk", "delayed")) - before; d != 1 {
		t.Errorf("delayed metric +%v, want +1", d)
	}
}

func TestAdmit_DelayHysteresisHolds(t *testing.T) {
	view := NewSaturationView(0)
	ls := newShedder(shedCfg(), view)
	view.Set("pool", Saturation{KVPerc: 75})
	go func() {
		time.Sleep(20 * time.Millisecond)
		view.Set("pool", Saturation{KVPerc: 65}) // below delay_at but inside the margin
	}()
	before := testutil.ToFloat64(metrics.LoadShedTotal.WithLabelValues("pool", "bulk", "blocked"))
	start := time.Now()
	ok, ra := ls.Admit(context.Background(), "pool", princ("free"))
	if ok || ra != 3 {
		t.Fatalf("inside hysteresis band must stay delayed then block: ok=%v ra=%d", ok, ra)
	}
	if el := time.Since(start); el < 250*time.Millisecond {
		t.Errorf("returned after %v, expected to wait ~delay_max", el)
	}
	if d := testutil.ToFloat64(metrics.LoadShedTotal.WithLabelValues("pool", "bulk", "blocked")) - before; d != 1 {
		t.Errorf("blocked metric +%v, want +1", d)
	}
}

func TestAdmit_DelayLosesSignalProceeds(t *testing.T) {
	view := NewSaturationView(0)
	ls := newShedder(shedCfg(), view)
	view.Set("pool", Saturation{KVPerc: 75})
	go func() {
		time.Sleep(20 * time.Millisecond)
		view.Delete("pool")
	}()
	if ok, _ := ls.Admit(context.Background(), "pool", princ("free")); !ok {
		t.Error("signal vanishing must fail safe (admit)")
	}
}

func TestAdmit_DelayRespectsContextCancel(t *testing.T) {
	cfg := shedCfg()
	cfg.DelayMax = "10s"
	view := NewSaturationView(0)
	ls := newShedder(cfg, view)
	view.Set("pool", Saturation{KVPerc: 75})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	start := time.Now()
	if ok, _ := ls.Admit(ctx, "pool", princ("free")); ok {
		t.Fatal("cancelled request must not be admitted")
	}
	if time.Since(start) > time.Second {
		t.Error("cancellation not honoured promptly")
	}
}

func TestLoadShedder_PerPoolOverride(t *testing.T) {
	global := shedCfg()
	off := config.LoadSheddingConfig{Enabled: false}
	cfg := &config.Config{
		LoadShedding: global,
		BackendPools: map[string]config.BackendPoolConfig{"quiet": {LoadShedding: &off}},
	}
	view := NewSaturationView(0)
	ls := NewLoadShedder(cfg, view)
	view.Set("quiet", Saturation{KVPerc: 99})
	view.Set("loud", Saturation{KVPerc: 99})
	if ok, _ := ls.Admit(context.Background(), "quiet", princ("free")); !ok {
		t.Error("pool override disabling shedding must admit")
	}
	if ok, _ := ls.Admit(context.Background(), "loud", princ("free")); ok {
		t.Error("pool inheriting global must shed")
	}
	if !ls.Enabled() || ls.Refresh() != 3*time.Second {
		t.Errorf("Enabled/Refresh wrong: %v %v", ls.Enabled(), ls.Refresh())
	}
	if (&LoadShedder{}).Enabled() {
		t.Error("zero shedder is disabled")
	}
}

func TestServeJSON_LoadShed_BlocksBeforeBackend(t *testing.T) {
	var calls int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, fakeResponse)
	}))
	defer backend.Close()

	view := NewSaturationView(0)
	view.Set("vllm-llama3", Saturation{KVPerc: 97})
	h := New(cache.NewNoop(), provider.NewRegistry(), &http.Client{Timeout: 5 * time.Second}, "", metrics.NoopTracker{}, AuditConfig{}, nil)
	h.WithLoadShedder(newShedder(shedCfg(), view))
	def := poolDef("vllm-llama3", backend.URL)

	serve := func(p *auth.Principal) *httptest.ResponseRecorder {
		return doServeJSON(h, def, chatBody, func(r *http.Request) {
			*r = *r.WithContext(auth.WithPrincipal(r.Context(), p))
		})
	}
	rr := serve(princ("free"))
	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") != "3" {
		t.Fatalf("got %d Retry-After=%q, want 503/3", rr.Code, rr.Header().Get("Retry-After"))
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Error("blocked request must not reach the backend")
	}
	if rr := serve(princ("vip")); rr.Code != http.StatusOK {
		t.Errorf("critical caller got %d, want 200", rr.Code)
	}

	// Streaming path shares the admission check.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody))
	req = req.WithContext(auth.WithPrincipal(req.Context(), princ("free")))
	rec := httptest.NewRecorder()
	h.ServeJSON(rec, req, def, []byte(`{"model":"my-alias","stream":true,"messages":[{"role":"user","content":"x"}]}`), "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("stream: got %d, want 503", rec.Code)
	}
}
