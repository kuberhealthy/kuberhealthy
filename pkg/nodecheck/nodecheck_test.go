package nodeCheck

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// init ensures node check tests emit verbose output for debugging failures.
func init() {
	// tests always run with debug logging
	log.SetLevel(log.DebugLevel)
}

// TestWaitForKuberhealthyEndpointReady verifies the helper returns an error when the endpoint cannot be reached.
func TestWaitForKuberhealthyEndpointReady(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	khEndpoint := "http://127.0.0.1:65535/"
	ctx, _ := context.WithTimeout(context.Background(), time.Second)
	err := <-waitForKuberhealthyEndpointReady(ctx, khEndpoint)
	if err == nil {
		t.Error("Negative test failed for waitForKuberhealthyEndpointReady")
	}
}

// newNodeServer starts a fake API server that answers every node GET with a node created at the
// given time, and returns a clientset pointed at it.
func newNodeServer(t *testing.T, created time.Time) *kubernetes.Clientset {
	t.Helper()

	// serve a single node object for any request
	node := corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: "new-node", CreationTimestamp: metav1.NewTime(created)},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(node)
		if err != nil {
			t.Errorf("encoding the node failed: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	// point a real clientset at the fake server
	client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("building the clientset failed: %v", err)
	}
	return client
}

// TestWaitForNodeAgeStopsOnContextDone verifies that waiting for a new node to reach its minimum age
// ends when the context is cancelled instead of sleeping for the full remaining time.
func TestWaitForNodeAgeStopsOnContextDone(t *testing.T) {
	t.Parallel()

	// a node created just now is an hour short of the minimum age
	client := newNodeServer(t, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// run the wait in the background so a hang fails the test instead of blocking it
	done := make(chan error, 1)
	go func() {
		done <- WaitForNodeAge(ctx, client, "new-node", time.Hour)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when the context ends before the node is old enough")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitForNodeAge kept sleeping after the context was cancelled")
	}
}

// TestWaitForNodeAgeOldNode verifies that a node older than the minimum age returns right away.
func TestWaitForNodeAgeOldNode(t *testing.T) {
	t.Parallel()

	// a node created two hours ago is already old enough
	client := newNodeServer(t, time.Now().Add(-2*time.Hour))

	err := WaitForNodeAge(context.Background(), client, "new-node", time.Hour)
	if err != nil {
		t.Fatalf("expected no error for an old node, got %v", err)
	}
}
