package main

import (
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/kuberhealthy"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestSetCheckStatusMergesAndClearsUUID verifies that setCheckStatus merges incoming
// fields without wiping timing fields, and that it clears the UUID to allow repeats.
func TestSetCheckStatusMergesAndClearsUUID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	t.Parallel()

	scheme := runtime.NewScheme()
	err := khapi.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}

	const (
		name      = "merge-check"
		namespace = "default"
	)
	originalLast := time.Now().Add(-2 * time.Minute).Unix()
	originalDur := 42 * time.Second

	existing := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: khapi.HealthCheckStatus{
			OK:                  false,
			Errors:              []string{"prior error"},
			ConsecutiveFailures: 2,
			LastRunDuration:     originalDur,
			Namespace:           "", // exercise defaulting path
			CurrentUUID:         "abc-123",
			LastRunUnix:         originalLast,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(existing).WithStatusSubresource(existing).Build()

	incoming := &khapi.HealthCheckStatus{OK: true, Errors: []string{}, CurrentUUID: ""}
	err = setCheckStatus(cl, name, namespace, "", incoming)
	if err != nil {
		t.Fatalf("setCheckStatus returned error: %v", err)
	}

	var updated khapi.HealthCheck
	err = cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: namespace}, &updated)
	if err != nil {
		t.Fatalf("failed to get updated object: %v", err)
	}

	if updated.Status.CurrentUUID != "" {
		t.Fatalf("currentUUID not cleared, got %q", updated.Status.CurrentUUID)
	}
	if !updated.Status.OK || len(updated.Status.Errors) != 0 {
		t.Fatalf("status not merged correctly: %+v", updated.Status)
	}
	if updated.Status.LastRunUnix != originalLast {
		t.Fatalf("lastRunUnix was modified: got %d want %d", updated.Status.LastRunUnix, originalLast)
	}
	if updated.Status.LastRunDuration != originalDur {
		t.Fatalf("runDuration was modified: got %s want %s", updated.Status.LastRunDuration, originalDur)
	}
	if updated.Status.ConsecutiveFailures != 0 {
		t.Fatalf("consecutiveFailures not reset on OK, got %d", updated.Status.ConsecutiveFailures)
	}
	if updated.Status.Namespace != namespace {
		t.Fatalf("status namespace not defaulted, got %q want %q", updated.Status.Namespace, namespace)
	}
}

// TestSetCheckStatusUpdatesRunDuration verifies that setCheckStatus persists a positive incoming LastRunDuration.
func TestSetCheckStatusUpdatesRunDuration(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	err := khapi.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}

	const (
		name      = "duration-check"
		namespace = "kuberhealthy"
	)
	existing := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: khapi.HealthCheckStatus{
			CurrentUUID: "run-uuid-1",
			LastRunUnix: time.Now().Add(-2 * time.Second).Unix(),
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(existing).WithStatusSubresource(existing).Build()

	wantDur := 1350 * time.Millisecond
	incoming := &khapi.HealthCheckStatus{
		OK:              true,
		Errors:          []string{},
		CurrentUUID:     "",
		LastRunDuration: wantDur,
	}
	err = setCheckStatus(cl, name, namespace, incoming)
	if err != nil {
		t.Fatalf("setCheckStatus returned error: %v", err)
	}

	var updated khapi.HealthCheck
	err = cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: namespace}, &updated)
	if err != nil {
		t.Fatalf("failed to get updated object: %v", err)
	}

	if updated.Status.LastRunDuration != wantDur {
		t.Fatalf("runDuration mismatch: got %s want %s", updated.Status.LastRunDuration, wantDur)
	}
}

// TestComputeCheckRunDuration verifies sub-second pod annotation precedence and LastRunUnix fallback.
func TestComputeCheckRunDuration(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	err := corev1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("failed to add corev1 scheme: %v", err)
	}

	now := time.Date(2026, 12, 3, 12, 0, 5, 750_000_000, time.UTC)
	podStart := now.Add(-1250 * time.Millisecond)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-scheduling-abcde",
			Namespace: "kuberhealthy",
			Labels: map[string]string{
				kuberhealthy.RunUUIDLabel: "uuid-1",
			},
			Annotations: map[string]string{
				kuberhealthy.StartTimeAnnotation: podStart.Format(time.RFC3339Nano),
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(pod).Build()
	hc := &khapi.HealthCheck{
		Status: khapi.HealthCheckStatus{
			LastRunUnix: now.Add(-5 * time.Second).Unix(),
		},
	}

	// Pod annotation takes precedence over coarse LastRunUnix.
	got, ok := computeCheckRunDuration(t.Context(), cl, hc, "kuberhealthy", "uuid-1", now)
	if !ok {
		t.Fatalf("expected duration to be computed from pod annotation")
	}
	if got != 1250*time.Millisecond {
		t.Fatalf("annotation duration mismatch: got %s want %s", got, 1250*time.Millisecond)
	}

	// Falls back to LastRunUnix when no matching pod exists.
	gotFallback, okFallback := computeCheckRunDuration(t.Context(), cl, hc, "kuberhealthy", "missing-uuid", now)
	if !okFallback {
		t.Fatalf("expected fallback duration to be computed from LastRunUnix")
	}
	wantFallback := now.Sub(time.Unix(hc.Status.LastRunUnix, 0))
	if gotFallback != wantFallback {
		t.Fatalf("fallback duration mismatch: got %s want %s", gotFallback, wantFallback)
	}

	// Returns false when neither pod annotation nor LastRunUnix is available.
	_, okNone := computeCheckRunDuration(t.Context(), cl, nil, "kuberhealthy", "missing-uuid", now)
	if okNone {
		t.Fatalf("expected ok=false when no start time is available")
	}
}
