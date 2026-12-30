package main

import (
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
	"github.com/kuberhealthy/kuberhealthy/v3/internal/metrics"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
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

// TestSetCheckStatusClearsUnmeasurableDuration verifies that a completed run
// cannot publish the previous run's duration when its start time is unusable.
func TestSetCheckStatusClearsUnmeasurableDuration(t *testing.T) {
	// Use fixed timestamps so clock skew is independent of test execution time.
	startedAt := time.Unix(1700000000, 900000000)
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	key := types.NamespacedName{Name: "pod-check", Namespace: "default"}

	for _, tc := range []struct {
		name        string
		lastRunUnix int64
		startMicros int64
	}{
		{name: "receiver clock 30 ms behind start", lastRunUnix: startedAt.Unix(), startMicros: startedAt.UnixMicro()},
		{name: "missing start time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The active run still has the preceding run's 42-second duration.
			check := &khapi.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Status: khapi.HealthCheckStatus{
					CurrentUUID:              "active-run",
					LastRunUnix:              tc.lastRunUnix,
					CurrentRunStartUnixMicro: tc.startMicros,
					LastRunDuration:          42 * time.Second,
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).Build()
			report := checkReport{
				pod:        PodReportInfo{Name: key.Name, Namespace: key.Namespace, UUID: check.CurrentUUID()},
				result:     health.Report{OK: true},
				receivedAt: startedAt.Add(-30 * time.Millisecond),
			}
			require.NoError(t, setCheckStatus(cl, report))

			// Accept the result and retire the run even without a valid measurement.
			var updated khapi.HealthCheck
			require.NoError(t, cl.Get(t.Context(), key, &updated))
			require.True(t, updated.Status.OK)
			require.Empty(t, updated.CurrentUUID())
			require.Zero(t, updated.Status.CurrentRunStartUnixMicro)
			require.Equal(t, tc.lastRunUnix, updated.Status.LastRunUnix)
			require.Zero(t, updated.Status.LastRunDuration)

			// The gauge must reflect the reset duration on the next scrape.
			state := health.NewState()
			state.CheckDetails[key.Name] = health.CheckDetail{HealthCheckStatus: updated.Status}
			scrape := metrics.GenerateMetrics(state, metrics.PromMetricsConfig{})
			require.Contains(t, scrape, "kuberhealthy_check_duration_seconds{check=\"pod-check\",namespace=\"default\"} 0.000000\n")
		})
	}
}
