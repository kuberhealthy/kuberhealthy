package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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

// TestPrometheusMetricsHandlerStopsListWhenRequestEnds verifies that the HealthCheck list behind
// /metrics follows the request context, so a scrape that times out against a stalled API server
// doesn't leave the handler blocked.
func TestPrometheusMetricsHandlerStopsListWhenRequestEnds(t *testing.T) {
	s := runtime.NewScheme()
	if err := khapi.AddToScheme(s); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	listErr := make(chan error, 1)
	stalled := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			select {
			case <-ctx.Done():
				listErr <- ctx.Err()
				return ctx.Err()
			case <-time.After(5 * time.Second):
				listErr <- errors.New("list was not cancelled")
				return errors.New("list was not cancelled")
			}
		},
	}).Build()

	origClient := Globals.khClient
	origConfig := GlobalConfig
	Globals.khClient = stalled
	GlobalConfig = &Config{}
	t.Cleanup(func() {
		Globals.khClient = origClient
		GlobalConfig = origConfig
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = prometheusMetricsHandler(httptest.NewRecorder(), req)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("metrics handler still blocked after the request was cancelled")
	}
	if err := <-listErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the list to end with context.Canceled, got %v", err)
	}
}
