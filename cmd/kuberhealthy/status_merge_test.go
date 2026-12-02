package main

import (
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestSetCheckStatusMergesAndClearsUUID verifies that report storage updates the duration
// and clears the UUID while preserving the start timestamp used by the scheduler.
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
	startedAt := time.Unix(1700000000, 900000000)
	originalLast := startedAt.Unix()
	originalDur := 42 * time.Second

	existing := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: khapi.HealthCheckStatus{
			OK:                       false,
			Errors:                   []string{"prior error"},
			ConsecutiveFailures:      2,
			LastRunDuration:          originalDur,
			Namespace:                "", // exercise defaulting path
			CurrentUUID:              "abc-123",
			LastRunUnix:              originalLast,
			CurrentRunStartUnixMicro: startedAt.UnixMicro(),
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(existing).WithStatusSubresource(existing).Build()

	receivedAt := startedAt.Add(200 * time.Millisecond)
	report := checkReport{
		pod:        PodReportInfo{Name: name, Namespace: namespace, UUID: existing.CurrentUUID()},
		result:     health.Report{OK: true},
		receivedAt: receivedAt,
	}
	err = setCheckStatus(cl, report)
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
	if updated.Status.CurrentRunStartUnixMicro != 0 {
		t.Fatal("completed run still has an active start time")
	}
	wantedDuration := 200 * time.Millisecond
	if updated.Status.LastRunDuration != wantedDuration {
		t.Fatalf("runDuration = %s, want %s", updated.Status.LastRunDuration, wantedDuration)
	}
	if updated.Status.ConsecutiveFailures != 0 {
		t.Fatalf("consecutiveFailures not reset on OK, got %d", updated.Status.ConsecutiveFailures)
	}
	if updated.Status.Namespace != namespace {
		t.Fatalf("status namespace not defaulted, got %q want %q", updated.Status.Namespace, namespace)
	}
}
