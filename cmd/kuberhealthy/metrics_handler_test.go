package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/metrics"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestPrometheusMetricsEndpoint verifies the /metrics route serves Prometheus metrics.
func TestPrometheusMetricsEndpoint(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping metrics handler test in short mode")
	}
	t.Parallel()
	origConfig := GlobalConfig
	t.Cleanup(func() {
		GlobalConfig = origConfig
	})

	s := runtime.NewScheme()
	err := khapi.AddToScheme(s)
	if err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).Build()
	origClient := Globals.khClient
	Globals.khClient = fakeClient
	t.Cleanup(func() { Globals.khClient = origClient })
	GlobalConfig = &Config{}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		err := prometheusMetricsHandler(w, r)
		if err != nil {
			t.Fatalf("handler error: %v", err)
		}
	}))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("failed to GET metrics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed reading body: %v", err)
	}
	if !strings.Contains(string(body), "kuberhealthy_cluster_state") {
		t.Fatalf("unexpected metrics body: %s", string(body))
	}
}

// TestPrometheusMetricsSameNameAcrossNamespaces verifies that checks sharing a name in different
// namespaces each get their own series.
func TestPrometheusMetricsSameNameAcrossNamespaces(t *testing.T) {
	origConfig := GlobalConfig
	t.Cleanup(func() { GlobalConfig = origConfig })

	s := runtime.NewScheme()
	err := khapi.AddToScheme(s)
	if err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	var checks []client.Object
	for _, ns := range []string{"team-a", "team-b"} {
		checks = append(checks, &khapi.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "daemonset", Namespace: ns},
			Status:     khapi.HealthCheckStatus{OK: true},
		})
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(checks...).Build()
	origClient := Globals.khClient
	Globals.khClient = fakeClient
	t.Cleanup(func() { Globals.khClient = origClient })

	tests := []struct {
		name       string
		namespaced bool
		want       []string
	}{
		{
			name:       "namespaced check label",
			namespaced: true,
			want: []string{
				`check="team-a/daemonset",error="",namespace="team-a"`,
				`check="team-b/daemonset",error="",namespace="team-b"`,
			},
		},
		{
			name:       "default check label",
			namespaced: false,
			want: []string{
				`check="daemonset",error="",namespace="team-a"`,
				`check="daemonset",error="",namespace="team-b"`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			GlobalConfig = &Config{PromMetricsConfig: metrics.PromMetricsConfig{NamespacedCheckLabel: tt.namespaced}}
			rec := httptest.NewRecorder()
			err := prometheusMetricsHandler(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if err != nil {
				t.Fatalf("handler error: %v", err)
			}
			body := rec.Body.String()
			for _, want := range tt.want {
				if !strings.Contains(body, "kuberhealthy_check{"+want) {
					t.Errorf("missing kuberhealthy_check series with %s in:\n%s", want, body)
				}
			}
		})
	}
}
