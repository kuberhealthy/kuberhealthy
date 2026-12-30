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

// stateTestScheme returns a scheme with the HealthCheck types registered.
func stateTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := khapi.AddToScheme(s); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	return s
}

// useStateClient swaps in c as the Kubernetes client for one test.
func useStateClient(t *testing.T, c client.Client) {
	t.Helper()
	origClient := Globals.khClient
	origConfig := GlobalConfig
	Globals.khClient = c
	GlobalConfig = &Config{}
	t.Cleanup(func() {
		Globals.khClient = origClient
		GlobalConfig = origConfig
	})
}

// TestStateListSurvivesRequestCancel verifies that /json and /metrics still finish the HealthCheck
// list after the request context is cancelled. net/http cancels it when a client half-closes its
// write side, and that client can still read the response.
func TestStateListSurvivesRequestCancel(t *testing.T) {
	release := make(chan struct{}, 1)
	listed := make(chan struct{}, 2)
	slow := fake.NewClientBuilder().WithScheme(stateTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listed <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	useStateClient(t, slow)

	for _, tc := range []struct {
		name    string
		path    string
		handler func(http.ResponseWriter, *http.Request) error
		want    string
	}{
		{name: "json", path: "/json", handler: healthCheckHandler, want: `"OK": true`},
		{name: "metrics", path: "/metrics", handler: prometheusMetricsHandler, want: "kuberhealthy_cluster_state 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			req := httptest.NewRequest(http.MethodGet, tc.path, nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = tc.handler(rec, req)
			}()
			<-listed
			cancel()
			release <- struct{}{}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not return")
			}
			if body := rec.Body.String(); !strings.Contains(body, tc.want) {
				t.Fatalf("expected %q in response after request cancel, got: %s", tc.want, body)
			}
		})
	}
}

// TestStateListTimesOutOnStalledAPIServer verifies that the HealthCheck list behind /metrics gives
// up after stateListTimeout, so scrapes against a stalled API server don't pile up.
func TestStateListTimesOutOnStalledAPIServer(t *testing.T) {
	listErr := make(chan error, 1)
	stalled := fake.NewClientBuilder().WithScheme(stateTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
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
	useStateClient(t, stalled)
	origTimeout := stateListTimeout
	stateListTimeout = 50 * time.Millisecond
	t.Cleanup(func() { stateListTimeout = origTimeout })

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = prometheusMetricsHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("metrics handler still blocked after the list timeout")
	}
	if err := <-listErr; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the list to end with context.DeadlineExceeded, got %v", err)
	}
}
