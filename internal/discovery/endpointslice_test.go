package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
)

func TestParseServiceURL(t *testing.T) {
	tests := []struct {
		raw    string
		ok     bool
		ns     string
		name   string
		scheme string
	}{
		{"http://svc.ns.svc", true, "ns", "svc", "http"},
		{"https://svc.ns.svc.cluster.local:8000", true, "ns", "svc", "https"},
		{"http://10.0.0.1:8000", false, "", "", ""},
		{"http://localhost:8000", false, "", "", ""},
		{"http://api.example.com", false, "", "", ""},
		{"http://svc.ns", false, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			ref, ok := parseServiceURL(tt.raw)
			if ok != tt.ok {
				t.Fatalf("ok=%v want %v", ok, tt.ok)
			}
			if ok && (ref.namespace != tt.ns || ref.name != tt.name || ref.scheme != tt.scheme) {
				t.Fatalf("got %+v", ref)
			}
		})
	}
}

const sliceJSON = `{"items":[
 {"ports":[{"port":8000}],"endpoints":[
  {"addresses":["10.0.0.1"],"conditions":{"ready":true}},
  {"addresses":["10.0.0.2"],"conditions":{"ready":false}},
  {"addresses":["10.0.0.3"],"conditions":{}}
 ]},
 {"ports":[{"port":9000}],"endpoints":[
  {"addresses":["10.0.0.4"],"conditions":{"ready":true}},
  {"addresses":["10.0.0.1"],"conditions":{"ready":true}}
 ]}
]}`

func TestFetchPods(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(sliceJSON))
	}))
	defer srv.Close()

	r := &EndpointSliceResolver{apiServer: srv.URL, token: "tok", client: srv.Client()}
	pods, err := r.fetchPods(context.Background(), svcRef{namespace: "ns", name: "svc", scheme: "http"})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(pods)
	want := []string{"http://10.0.0.1:8000", "http://10.0.0.3:8000", "http://10.0.0.4:9000", "http://10.0.0.1:9000"}
	sort.Strings(want)
	if len(pods) != len(want) {
		t.Fatalf("got %v want %v", pods, want)
	}
	for i := range pods {
		if pods[i] != want[i] {
			t.Fatalf("got %v want %v", pods, want)
		}
	}
	if gotPath != "/apis/discovery.k8s.io/v1/namespaces/ns/endpointslices" || gotAuth != "Bearer tok" {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
}

func TestFetchPodsErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	r := &EndpointSliceResolver{apiServer: srv.URL, client: srv.Client()}
	if _, err := r.fetchPods(context.Background(), svcRef{namespace: "ns", name: "svc", scheme: "http"}); err == nil {
		t.Fatal("expected error on 403")
	}
}
