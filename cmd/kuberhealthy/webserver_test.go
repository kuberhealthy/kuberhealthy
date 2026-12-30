package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestWebServerHandlers checks that JSON and root handlers return HTTP 200.
func TestWebServerHandlers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping web server handler test in short mode")
	}
	t.Parallel()
	mux := newServeMux()
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, p := range []string{"/", "/json"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("failed to GET %s: %v", p, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200 for %s got %d", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// TestRootServesUserInterface ensures the root endpoint serves the HTML status page.
func TestRootServesUserInterface(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping UI server test in short mode")
	}
	t.Parallel()
	mux := newServeMux()
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, u := range []string{ts.URL, ts.URL + "/"} {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("failed to GET %s: %v", u, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200 for %s got %d", u, resp.StatusCode)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}
		if !strings.Contains(string(b), "<title>Kuberhealthy Status</title>") {
			t.Fatalf("expected status page HTML for %s", u)
		}
	}
}

// TestHealthzHandler ensures the /healthz endpoint reports OK.
func TestHealthzHandler(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping healthz handler test in short mode")
	}
	t.Parallel()
	orig := Globals.kubeClient
	Globals.kubeClient = fake.NewSimpleClientset()
	t.Cleanup(func() { Globals.kubeClient = orig })

	mux := newServeMux()
	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("failed to GET /healthz: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 got %d", resp.StatusCode)
	}
	if string(b) != "OK" {
		t.Fatalf("expected body OK got %q", string(b))
	}
}

// TestHealthzHandlerDoesNotCallAPIServer ensures /healthz stays OK and makes no Kubernetes API call
// when the API server is unreachable, so probes don't restart Kuberhealthy during an outage.
func TestHealthzHandlerDoesNotCallAPIServer(t *testing.T) {
	client := fake.NewSimpleClientset()
	var calls atomic.Int32
	client.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		return true, nil, errors.New("connection refused")
	})

	orig := Globals.kubeClient
	Globals.kubeClient = client
	t.Cleanup(func() { Globals.kubeClient = orig })

	rec := httptest.NewRecorder()
	if err := healthzHandler(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil)); err != nil {
		t.Fatalf("healthzHandler returned error: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200 got %d", rec.Code)
	}
	if rec.Body.String() != "OK" {
		t.Fatalf("expected body OK got %q", rec.Body.String())
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("expected no Kubernetes API calls, got %d", n)
	}
}
