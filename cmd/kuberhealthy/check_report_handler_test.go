package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestCheckReportHandler validates the check report handler logic.
func TestCheckReportHandler(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping check report handler test in short mode")
	}
	// preserve original function implementations
	origValidateHeader := validateUsingRequestHeaderFunc
	origStore := storeCheckStateFunc
	origClient := Globals.khClient
	origKH := Globals.kh
	defer func() {
		validateUsingRequestHeaderFunc = origValidateHeader
		storeCheckStateFunc = origStore
		Globals.khClient = origClient
		Globals.kh = origKH
	}()
	Globals.khClient = nil
	Globals.kh = nil

	// valid report is persisted and returns HTTP 200
	t.Run("valid report", func(t *testing.T) {
		validateUsingRequestHeaderFunc = func(ctx context.Context, r *http.Request) (PodReportInfo, bool, error) {
			return PodReportInfo{Name: "my-check", Namespace: "my-namespace", UUID: "abc"}, true, nil
		}
		var storedName, storedNamespace, storedUUID string
		var storedDetails *khapi.HealthCheckStatus
		storeCheckStateFunc = func(_ client.Client, name, namespace, runUUID string, details *khapi.HealthCheckStatus) error {
			storedName = name
			storedNamespace = namespace
			storedUUID = runUUID
			storedDetails = details
			return nil
		}

		report := health.Report{OK: true}
		b, err := json.Marshal(report)
		if err != nil {
			t.Fatalf("failed to marshal report: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		err = checkReportHandler(rr, req)
		if err != nil {
			t.Fatalf("handler returned error: %v", err)
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("expected status %d, got %d", http.StatusOK, rr.Code)
		}
		if storedName != "my-check" || storedNamespace != "my-namespace" {
			t.Fatalf("storeCheckState called with unexpected values: %s %s", storedName, storedNamespace)
		}
		if storedUUID != "abc" {
			t.Fatalf("storeCheckState called with unexpected run uuid: %q", storedUUID)
		}
		if storedDetails == nil || !storedDetails.OK {
			t.Fatalf("storeCheckState received incorrect details: %+v", storedDetails)
		}
	})

	// a report lacking error details while not OK results in a bad request
	t.Run("missing error when not OK", func(t *testing.T) {
		validateUsingRequestHeaderFunc = func(ctx context.Context, r *http.Request) (PodReportInfo, bool, error) {
			return PodReportInfo{Name: "my-check", Namespace: "my-namespace", UUID: "abc"}, true, nil
		}
		storeCalled := false
		storeCheckStateFunc = func(client.Client, string, string, string, *khapi.HealthCheckStatus) error {
			storeCalled = true
			return nil
		}

		report := health.Report{OK: false}
		b, err := json.Marshal(report)
		if err != nil {
			t.Fatalf("failed to marshal report: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		err = checkReportHandler(rr, req)
		if err != nil {
			t.Fatalf("handler returned error: %v", err)
		}
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected status %d, got %d", http.StatusBadRequest, rr.Code)
		}
		if storeCalled {
			t.Fatalf("storeCheckState should not be called on invalid report")
		}
	})

	// providing errors while OK leads to a bad request and no state storage
	t.Run("errors present when OK", func(t *testing.T) {
		validateUsingRequestHeaderFunc = func(ctx context.Context, r *http.Request) (PodReportInfo, bool, error) {
			return PodReportInfo{Name: "my-check", Namespace: "my-namespace", UUID: "abc"}, true, nil
		}
		storeCalled := false
		storeCheckStateFunc = func(client.Client, string, string, string, *khapi.HealthCheckStatus) error {
			storeCalled = true
			return nil
		}

		report := health.Report{OK: true, Errors: []string{"error"}}
		b, err := json.Marshal(report)
		if err != nil {
			t.Fatalf("failed to marshal report: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		err = checkReportHandler(rr, req)
		if err != nil {
			t.Fatalf("handler returned error: %v", err)
		}
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected status %d, got %d", http.StatusBadRequest, rr.Code)
		}
		if storeCalled {
			t.Fatalf("storeCheckState should not be called on invalid report")
		}
	})

	t.Run("reject report after timeout", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, khapi.AddToScheme(scheme))

		started := time.Now().Add(-time.Minute)
		timeout := time.Second

		check := &khapi.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "expired-check",
				Namespace:       "default",
				ResourceVersion: "1",
			},
			Spec: khapi.HealthCheckSpec{
				Timeout: &metav1.Duration{Duration: timeout},
			},
			Status: khapi.HealthCheckStatus{
				LastRunUnix: started.Unix(),
				CurrentUUID: "expired-uuid",
				OK:          true,
			},
		}

		cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
		fetched := &khapi.HealthCheck{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(check), fetched))
		require.Equal(t, check.Status.LastRunUnix, fetched.Status.LastRunUnix)
		require.Equal(t, check.Status.CurrentUUID, fetched.Status.CurrentUUID)
		Globals.khClient = cl
		Globals.kh = nil
		t.Cleanup(func() {
			Globals.khClient = nil
			Globals.kh = nil
		})

		validateUsingRequestHeaderFunc = func(ctx context.Context, r *http.Request) (PodReportInfo, bool, error) {
			return PodReportInfo{Name: check.Name, Namespace: check.Namespace, UUID: check.CurrentUUID()}, true, nil
		}
		storeCalled := false
		storeCheckStateFunc = func(client.Client, string, string, string, *khapi.HealthCheckStatus) error {
			storeCalled = true
			return nil
		}

		report := health.Report{OK: true}
		b, err := json.Marshal(report)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		require.NoError(t, checkReportHandler(rr, req))
		require.Equal(t, http.StatusGone, rr.Code)
		require.False(t, storeCalled)
	})

	// a run that stops being current while its report is stored is rejected as gone
	t.Run("run no longer current when storing", func(t *testing.T) {
		Globals.khClient = nil
		Globals.kh = nil
		validateUsingRequestHeaderFunc = func(ctx context.Context, r *http.Request) (PodReportInfo, bool, error) {
			return PodReportInfo{Name: "my-check", Namespace: "my-namespace", UUID: "abc"}, true, nil
		}
		storeCheckStateFunc = func(client.Client, string, string, string, *khapi.HealthCheckStatus) error {
			return fmt.Errorf("failed to update healthcheck status: %w", errStaleReport)
		}

		b, err := json.Marshal(health.Report{OK: true})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()

		require.NoError(t, checkReportHandler(rr, req))
		require.Equal(t, http.StatusGone, rr.Code)
	})
}
