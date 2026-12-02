package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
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

// TestHealthzHandlerIgnoresStalledAPIServer ensures a Kubernetes API server that
// does not answer cannot fail the probes and restart Kuberhealthy.
func TestHealthzHandlerIgnoresStalledAPIServer(t *testing.T) {
	// The API server holds every request until the test is over.
	release := make(chan struct{})
	apiServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer apiServer.Close()

	// Point the global client at the stalled API server.
	stalledClient, err := kubernetes.NewForConfig(&rest.Config{Host: apiServer.URL})
	if err != nil {
		t.Fatalf("failed to create kubernetes client: %v", err)
	}
	orig := Globals.kubeClient
	Globals.kubeClient = stalledClient
	t.Cleanup(func() { Globals.kubeClient = orig })

	// Serve the handlers with that client in place.
	mux := newServeMux()
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Release the API server first, because closing a server waits for its requests.
	defer close(release)

	// A handler that waits for the API server runs into this timeout.
	probe := http.Client{Timeout: 5 * time.Second}
	resp, err := probe.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("failed to GET /healthz: %v", err)
	}
	defer resp.Body.Close()

	// The process is up, so the probe passes.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 got %d", resp.StatusCode)
	}
}
