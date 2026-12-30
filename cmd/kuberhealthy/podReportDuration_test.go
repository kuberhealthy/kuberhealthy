package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/kuberhealthy"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestPodReportExportsRunDuration verifies that a completed pod run updates the duration metric.
func TestPodReportExportsRunDuration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		ok       bool
		previous time.Duration
	}{
		{name: "first successful run", body: `{"ok":true}`, ok: true},
		{name: "failed run replaces previous duration", body: `{"ok":false,"errors":["check failed"]}`, previous: 42 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Model a scheduler that started this pod check twelve seconds ago.
			scheme := runtime.NewScheme()
			require.NoError(t, khapi.AddToScheme(scheme))
			check := &khapi.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-check", Namespace: "default"},
				Spec:       khapi.HealthCheckSpec{Timeout: &metav1.Duration{Duration: time.Minute}},
				Status: khapi.HealthCheckStatus{
					CurrentUUID:     "active-run",
					LastRunUnix:     time.Now().Add(-12 * time.Second).Unix(),
					LastRunDuration: tc.previous,
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).Build()
			oldClient, oldController, oldConfig := Globals.khClient, Globals.kh, GlobalConfig
			Globals.khClient, Globals.kh, GlobalConfig = cl, &kuberhealthy.Kuberhealthy{CheckClient: cl}, &Config{}
			t.Cleanup(func() {
				Globals.khClient, Globals.kh, GlobalConfig = oldClient, oldController, oldConfig
			})
			mux := newServeMux()

			// Submit the result through the HTTP handler and verify the new run duration was stored.
			request := httptest.NewRequest(http.MethodPost, "/check", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("kh-run-uuid", check.CurrentUUID())
			result := httptest.NewRecorder()
			mux.ServeHTTP(result, request)
			require.Equal(t, http.StatusOK, result.Code)
			var updated khapi.HealthCheck
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(check), &updated))
			require.Equal(t, tc.ok, updated.Status.OK)
			require.Empty(t, updated.CurrentUUID())
			require.GreaterOrEqual(t, updated.Status.LastRunDuration, 12*time.Second)
			require.Less(t, updated.Status.LastRunDuration, 42*time.Second)

			// The scrape must include the newly saved duration in seconds.
			metrics := httptest.NewRecorder()
			mux.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			require.Equal(t, http.StatusOK, metrics.Code)
			wantSample := fmt.Sprintf("kuberhealthy_check_duration_seconds{check=\"pod-check\",namespace=\"default\"} %.6f\n", updated.Status.LastRunDuration.Seconds())
			require.Contains(t, metrics.Body.String(), wantSample)
		})
	}
}
