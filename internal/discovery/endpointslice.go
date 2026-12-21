// Package discovery resolves Service URLs to live pod URLs via the EndpointSlice API.
package discovery

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	tokenPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	caPath        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	namespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

type svcRef struct {
	namespace string
	name      string
	scheme    string // http / https, from the member URL
}

// EndpointSliceResolver polls ready pod URLs per member Service; disabled returns nil from Pods.
type EndpointSliceResolver struct {
	enabled   bool
	apiServer string
	token     string
	tokenFile string
	client    *http.Client
	interval  time.Duration

	refs map[string]svcRef // memberURL -> Service it resolves to

	mu    sync.RWMutex
	cache map[string][]string // memberURL -> pod URLs
}

func NewEndpointSliceResolver(memberURLs []string, interval time.Duration) *EndpointSliceResolver {
	r := &EndpointSliceResolver{
		interval: interval,
		refs:     make(map[string]svcRef),
		cache:    make(map[string][]string),
	}
	if interval <= 0 {
		r.interval = 5 * time.Second
	}

	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		slog.Info("endpointslice discovery disabled (not in-cluster)")
		return r
	}

	token, err := os.ReadFile(tokenPath)
	if err != nil {
		slog.Warn("endpointslice discovery disabled (no service-account token)", "error", err)
		return r
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		slog.Warn("endpointslice discovery disabled (no CA)", "error", err)
		return r
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		slog.Warn("endpointslice discovery disabled (bad CA)")
		return r
	}

	for _, m := range memberURLs {
		ref, ok := parseServiceURL(m)
		if !ok {
			slog.Warn("endpointslice discovery: member URL is not an in-cluster Service DNS name, skipping", "url", m)
			continue
		}
		r.refs[m] = ref
	}
	if len(r.refs) == 0 {
		return r
	}

	r.enabled = true
	r.apiServer = fmt.Sprintf("https://%s:%s", host, port)
	r.token = strings.TrimSpace(string(token))
	r.tokenFile = tokenPath
	r.client = &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	return r
}

func (r *EndpointSliceResolver) Enabled() bool { return r != nil && r.enabled }

func (r *EndpointSliceResolver) Start(ctx context.Context) {
	if !r.Enabled() {
		return
	}
	r.refresh(ctx)
	go func() {
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.refresh(ctx)
			}
		}
	}()
}

func (r *EndpointSliceResolver) Pods(memberURL string) []string {
	if !r.Enabled() {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	pods := r.cache[memberURL]
	if len(pods) == 0 {
		return nil
	}
	out := make([]string, len(pods))
	copy(out, pods)
	return out
}

func (r *EndpointSliceResolver) refresh(ctx context.Context) {
	if r.tokenFile != "" {
		if b, err := os.ReadFile(r.tokenFile); err == nil {
			r.token = strings.TrimSpace(string(b))
		}
	}
	for memberURL, ref := range r.refs {
		pods, err := r.fetchPods(ctx, ref)
		if err != nil {
			slog.Warn("endpointslice discovery refresh failed, keeping last known set",
				"service", ref.namespace+"/"+ref.name, "error", err)
			continue
		}
		r.mu.Lock()
		r.cache[memberURL] = pods
		r.mu.Unlock()
	}
}

type endpointSliceList struct {
	Items []struct {
		Endpoints []struct {
			Addresses  []string `json:"addresses"`
			Conditions struct {
				Ready *bool `json:"ready"`
			} `json:"conditions"`
		} `json:"endpoints"`
		Ports []struct {
			Port int `json:"port"`
		} `json:"ports"`
	} `json:"items"`
}

func (r *EndpointSliceResolver) fetchPods(ctx context.Context, ref svcRef) ([]string, error) {
	endpoint := fmt.Sprintf("%s/apis/discovery.k8s.io/v1/namespaces/%s/endpointslices?labelSelector=%s",
		r.apiServer, ref.namespace,
		url.QueryEscape("kubernetes.io/service-name="+ref.name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apiserver returned %d", resp.StatusCode)
	}
	var list endpointSliceList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}

	var pods []string
	seen := make(map[string]bool)
	for _, slice := range list.Items {
		port := 0
		if len(slice.Ports) > 0 {
			port = slice.Ports[0].Port
		}
		for _, ep := range slice.Endpoints {
			// ready==nil is treated as ready, matching Kubernetes' own default.
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			for _, addr := range ep.Addresses {
				u := ref.scheme + "://" + addr
				if port > 0 {
					u = fmt.Sprintf("%s://%s:%d", ref.scheme, addr, port)
				}
				if !seen[u] {
					seen[u] = true
					pods = append(pods, u)
				}
			}
		}
	}
	return pods, nil
}

// parseServiceURL accepts only <svc>.<ns>.svc[...] hostnames.
func parseServiceURL(raw string) (svcRef, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return svcRef{}, false
	}
	labels := strings.Split(u.Hostname(), ".")
	if len(labels) < 3 || labels[2] != "svc" {
		return svcRef{}, false
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "http"
	}
	return svcRef{namespace: labels[1], name: labels[0], scheme: scheme}, true
}
