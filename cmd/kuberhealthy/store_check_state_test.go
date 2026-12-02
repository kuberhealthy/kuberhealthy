package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type conflictClient struct {
	client.Client
	updateCalls int
}

// Status wraps the underlying status writer so the test can inject a conflict.
func (c *conflictClient) Status() client.StatusWriter {
	return &conflictStatusWriter{StatusWriter: c.Client.Status(), parent: c}
}

type conflictStatusWriter struct {
	client.StatusWriter
	parent *conflictClient
}

// Update returns a conflict error on the first call and delegates to the embedded writer afterward.
func (w *conflictStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.parent.updateCalls++
	if w.parent.updateCalls == 1 {
		// simulate resource version conflicts so storeCheckState must retry
		return apierrors.NewConflict(khapi.GroupVersion.WithResource("healthchecks").GroupResource(), obj.GetName(), fmt.Errorf("the object has been modified"))
	}
	return w.StatusWriter.Update(ctx, obj, opts...)
}

// TestStoreCheckStateRetriesOnConflict verifies that storeCheckState retries updates when a conflict occurs.
func TestStoreCheckStateRetriesOnConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	err := khapi.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	existing := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "conflict-check",
			Namespace: "default",
		},
		Status: khapi.HealthCheckStatus{CurrentUUID: "active-run"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()
	cc := &conflictClient{Client: fakeClient}

	report := checkReport{
		pod:        PodReportInfo{Name: existing.Name, Namespace: existing.Namespace, UUID: existing.CurrentUUID()},
		result:     health.Report{OK: true},
		receivedAt: time.Now(),
	}
	err = storeCheckState(cc, report)
	if err != nil {
		t.Fatalf("storeCheckState returned error: %v", err)
	}
	if cc.updateCalls < 2 {
		t.Fatalf("expected at least 2 update calls, got %d", cc.updateCalls)
	}

	var updated khapi.HealthCheck
	err = cc.Get(context.Background(), types.NamespacedName{Name: "conflict-check", Namespace: "default"}, &updated)
	if err != nil {
		t.Fatalf("failed to get updated healthcheck: %v", err)
	}
	if !updated.Status.OK {
		t.Fatalf("expected status OK true, got false")
	}
}

// TestStoreCheckStateRejectsReplacedRun verifies a conflict retry cannot overwrite a newer run.
func TestStoreCheckStateRejectsReplacedRun(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	startedAt := time.Now().Add(-5 * time.Second)
	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "replaced-run", Namespace: "default"},
		Status:     khapi.HealthCheckStatus{CurrentUUID: "old-uuid", LastRunUnix: startedAt.Unix()},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).Build()
	key := client.ObjectKeyFromObject(check)
	cc := &timeoutRaceClient{Client: cl}
	cc.concurrent = func(c client.Client) error {
		// Replace the run before the second attempt reads its status.
		var latest khapi.HealthCheck
		require.NoError(t, c.Get(t.Context(), key, &latest))
		latest.SetCurrentUUID("new-uuid")
		latest.Status.LastRunUnix = startedAt.Add(time.Second).Unix()
		latest.Status.LastRunDuration = 42 * time.Second
		return c.Status().Update(t.Context(), &latest)
	}
	report := checkReport{
		pod:        PodReportInfo{Name: check.Name, Namespace: check.Namespace, UUID: check.CurrentUUID()},
		result:     health.Report{OK: true},
		receivedAt: time.Now(),
	}

	// The new run's UUID, counters, and duration must be left alone.
	require.ErrorIs(t, storeCheckState(cc, report), errStaleReport)
	var updated khapi.HealthCheck
	require.NoError(t, cl.Get(t.Context(), key, &updated))
	require.Equal(t, "new-uuid", updated.CurrentUUID())
	require.Zero(t, updated.Status.SuccessCount)
	require.Equal(t, 42*time.Second, updated.Status.LastRunDuration)
}

type failingClient struct {
	client.Client
	err         error
	updateCalls int
}

// Status wraps the underlying status writer so every update fails with err.
func (c *failingClient) Status() client.StatusWriter {
	return &failingStatusWriter{StatusWriter: c.Client.Status(), parent: c}
}

type failingStatusWriter struct {
	client.StatusWriter
	parent *failingClient
}

// Update always returns the parent's error.
func (w *failingStatusWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	w.parent.updateCalls++
	return w.parent.err
}

// TestStoreCheckStateRetryLimits verifies that only conflicts are retried and
// that a conflict which never clears is given up on.
func TestStoreCheckStateRetryLimits(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := khapi.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	gr := khapi.GroupVersion.WithResource("healthchecks").GroupResource()

	cases := []struct {
		name      string
		err       error
		wantCalls int
	}{
		{name: "other error is not retried", err: apierrors.NewForbidden(gr, "limit-check", fmt.Errorf("nope")), wantCalls: 1},
		{name: "persistent conflict gives up", err: apierrors.NewConflict(gr, "limit-check", fmt.Errorf("the object has been modified")), wantCalls: retry.DefaultRetry.Steps},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing := &khapi.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "limit-check", Namespace: "default"},
				Status:     khapi.HealthCheckStatus{CurrentUUID: "active-run"},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()
			fc := &failingClient{Client: fakeClient, err: tc.err}

			report := checkReport{
				pod:        PodReportInfo{Name: existing.Name, Namespace: existing.Namespace, UUID: existing.CurrentUUID()},
				result:     health.Report{OK: true},
				receivedAt: time.Now(),
			}
			err := storeCheckState(fc, report)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("expected the update error to be wrapped, got %v", err)
			}
			if fc.updateCalls != tc.wantCalls {
				t.Fatalf("expected %d update calls, got %d", tc.wantCalls, fc.updateCalls)
			}
		})
	}
}

// timeoutRaceClient fails the first status update with a conflict after another writer has already
// moved the check on, the way the timeout watcher does when it fails a run and clears its UUID.
type timeoutRaceClient struct {
	client.Client
	updateCalls int
	concurrent  func(client.Client) error
}

// Status wraps the underlying status writer so the test can interleave a concurrent update.
func (c *timeoutRaceClient) Status() client.StatusWriter {
	return &timeoutRaceStatusWriter{StatusWriter: c.Client.Status(), parent: c}
}

type timeoutRaceStatusWriter struct {
	client.StatusWriter
	parent *timeoutRaceClient
}

// Update applies the concurrent change and returns a conflict on the first call.
func (w *timeoutRaceStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.parent.updateCalls++
	if w.parent.updateCalls == 1 {
		err := w.parent.concurrent(w.parent.Client)
		if err != nil {
			return err
		}
		return apierrors.NewConflict(khapi.GroupVersion.WithResource("healthchecks").GroupResource(), obj.GetName(), fmt.Errorf("the object has been modified"))
	}
	return w.StatusWriter.Update(ctx, obj, opts...)
}

// deleteBeforeUpdateClient deletes the check right before its status update, the way a user
// deleting the HealthCheck between the status read and write would.
type deleteBeforeUpdateClient struct {
	client.Client
}

// Status wraps the underlying status writer so the check is gone by the time it writes.
func (c *deleteBeforeUpdateClient) Status() client.StatusWriter {
	return &deleteBeforeUpdateStatusWriter{StatusWriter: c.Client.Status(), parent: c}
}

type deleteBeforeUpdateStatusWriter struct {
	client.StatusWriter
	parent *deleteBeforeUpdateClient
}

// Update deletes the object and then delegates, so the write returns NotFound.
func (w *deleteBeforeUpdateStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	err := w.parent.Client.Delete(ctx, obj)
	if err != nil {
		return err
	}
	return w.StatusWriter.Update(ctx, obj, opts...)
}

// TestStoreCheckStateRejectsStaleRun verifies that a report is only stored while its run is still current.
func TestStoreCheckStateRejectsStaleRun(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := khapi.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}
	nn := types.NamespacedName{Name: "stale-check", Namespace: "default"}
	// Each report belongs to run-1, even if the stored check changes during a retry.
	report := checkReport{
		pod:        PodReportInfo{Name: nn.Name, Namespace: nn.Namespace, UUID: "run-1"},
		result:     health.Report{OK: true},
		receivedAt: time.Now(),
	}
	timeoutMessage := "check run run-1 timed out after 30s"

	newCheck := func(currentUUID string) *khapi.HealthCheck {
		return &khapi.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Status: khapi.HealthCheckStatus{
				OK:           true,
				CurrentUUID:  currentUUID,
				SuccessCount: 3,
			},
		}
	}
	failRun := func(c client.Client) error {
		check, err := khapi.GetCheck(context.Background(), c, nn)
		if err != nil {
			return err
		}
		check.SetCheckExecutionError([]string{timeoutMessage})
		check.SetNotOK()
		check.Status.FailureCount++
		check.Status.CurrentUUID = ""
		return c.Status().Update(context.Background(), check)
	}

	t.Run("run timed out while the report was being stored", func(t *testing.T) {
		existing := newCheck("run-1")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()
		rc := &timeoutRaceClient{Client: fakeClient, concurrent: failRun}

		err := storeCheckState(rc, report)
		if !errors.Is(err, errStaleReport) {
			t.Fatalf("expected errStaleReport, got %v", err)
		}

		var updated khapi.HealthCheck
		if err := fakeClient.Get(context.Background(), nn, &updated); err != nil {
			t.Fatalf("failed to get healthcheck: %v", err)
		}
		if updated.Status.OK || len(updated.Status.Errors) != 1 || updated.Status.Errors[0] != timeoutMessage {
			t.Fatalf("timeout failure was overwritten: %+v", updated.Status)
		}
		if updated.Status.SuccessCount != 3 || updated.Status.FailureCount != 1 {
			t.Fatalf("run counted twice: success=%d failure=%d", updated.Status.SuccessCount, updated.Status.FailureCount)
		}
	})

	t.Run("a newer run already started", func(t *testing.T) {
		existing := newCheck("run-2")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()

		lateReport := report
		lateReport.result = health.Report{OK: false, Errors: []string{"late"}}
		err := storeCheckState(fakeClient, lateReport)
		if !errors.Is(err, errStaleReport) {
			t.Fatalf("expected errStaleReport, got %v", err)
		}

		var updated khapi.HealthCheck
		if err := fakeClient.Get(context.Background(), nn, &updated); err != nil {
			t.Fatalf("failed to get healthcheck: %v", err)
		}
		if updated.Status.CurrentUUID != "run-2" {
			t.Fatalf("newer run uuid was cleared, got %q", updated.Status.CurrentUUID)
		}
		if !updated.Status.OK || updated.Status.FailureCount != 0 {
			t.Fatalf("late report was applied: %+v", updated.Status)
		}
	})

	t.Run("check deleted while the run was reporting", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

		err := storeCheckState(fakeClient, report)
		if !errors.Is(err, errStaleReport) {
			t.Fatalf("expected errStaleReport, got %v", err)
		}

		var recreated khapi.HealthCheck
		err = fakeClient.Get(context.Background(), nn, &recreated)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected the deleted check to stay deleted, got %v", err)
		}
	})

	t.Run("check deleted between the status read and write", func(t *testing.T) {
		existing := newCheck("run-1")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()
		dc := &deleteBeforeUpdateClient{Client: fakeClient}

		err := storeCheckState(dc, report)
		if !errors.Is(err, errStaleReport) {
			t.Fatalf("expected errStaleReport, got %v", err)
		}

		var recreated khapi.HealthCheck
		err = fakeClient.Get(context.Background(), nn, &recreated)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected the deleted check to stay deleted, got %v", err)
		}
	})

	t.Run("current run is stored", func(t *testing.T) {
		existing := newCheck("run-1")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).WithStatusSubresource(existing).Build()

		err := storeCheckState(fakeClient, report)
		if err != nil {
			t.Fatalf("storeCheckState returned error: %v", err)
		}

		var updated khapi.HealthCheck
		if err := fakeClient.Get(context.Background(), nn, &updated); err != nil {
			t.Fatalf("failed to get healthcheck: %v", err)
		}
		if updated.Status.CurrentUUID != "" || updated.Status.SuccessCount != 4 {
			t.Fatalf("report not stored: %+v", updated.Status)
		}
	})
}
