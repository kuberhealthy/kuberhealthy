package checkclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/envs"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
)

// TestReportSuccessAndFailure verifies success and failure reports send expected JSON and headers.
func TestReportSuccessAndFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	tests := []struct {
		name     string
		call     func() error
		expected khapi.HealthCheckStatus
	}{
		// success reports a healthy status with no errors
		{
			name: "success",
			call: ReportSuccess,
			expected: khapi.HealthCheckStatus{
				OK:     true,
				Errors: []string{},
			},
		},
		// failure reports an unhealthy status with provided errors
		{
			name: "failure",
			call: func() error { return ReportFailure([]string{"err1", "err2"}) },
			expected: khapi.HealthCheckStatus{
				OK:     false,
				Errors: []string{"err1", "err2"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotHeader string
			var gotBody []byte
			// track the reporting endpoint path sent by the client
			var gotPath string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// capture request details so we can assert on them later
				gotHeader = r.Header.Get("kh-run-uuid")
				gotPath = r.URL.Path
				var err error
				gotBody, err = io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("failed reading body: %v", err)
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			uuid := "test-uuid"
			t.Setenv(envs.KHReportingURL, srv.URL+"/check")
			t.Setenv(envs.KHRunUUID, uuid)

			err := tc.call()
			if err != nil {
				t.Fatalf("call returned error: %v", err)
			}

			if gotHeader != uuid {
				t.Fatalf("kh-run-uuid header = %q, want %q", gotHeader, uuid)
			}
			if gotPath != "/check" {
				t.Fatalf("report path = %q, want %q", gotPath, "/check")
			}

			var status khapi.HealthCheckStatus
			err = json.Unmarshal(gotBody, &status)
			if err != nil {
				t.Fatalf("failed to unmarshal body: %v", err)
			}
			if status.OK != tc.expected.OK {
				t.Fatalf("status OK = %v, want %v", status.OK, tc.expected.OK)
			}
			if len(status.Errors) != len(tc.expected.Errors) {
				t.Fatalf("errors length = %d, want %d", len(status.Errors), len(tc.expected.Errors))
			}
			for i := range status.Errors {
				if status.Errors[i] != tc.expected.Errors[i] {
					t.Fatalf("error[%d] = %q, want %q", i, status.Errors[i], tc.expected.Errors[i])
				}
			}
		})
	}
}

// TestSendReportRetry ensures ReportSuccess retries once after an initial server error.
func TestSendReportRetry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	var reqs int
	// record each request path across retries
	var paths []string
	// guard the path slice since the handler runs in another goroutine
	var pathMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// track the request path for validation
		reqs++
		pathMu.Lock()
		paths = append(paths, r.URL.Path)
		pathMu.Unlock()
		if reqs == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	uuid := "retry-uuid"
	t.Setenv(envs.KHReportingURL, srv.URL+"/check")
	t.Setenv(envs.KHRunUUID, uuid)

	err := ReportSuccess()
	if err != nil {
		t.Fatalf("ReportSuccess returned error: %v", err)
	}

	if reqs != 2 {
		t.Fatalf("expected 2 requests, got %d", reqs)
	}

	// ensure both attempts hit the /check endpoint
	for _, path := range paths {
		if path != "/check" {
			t.Fatalf("report path = %q, want %q", path, "/check")
		}
	}
}

// TestReportRetryResendsBody verifies a retry after a dropped connection still sends the whole report.
func TestReportRetryResendsBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string

	// drop the connection on the first report, then accept every later one
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}
	}))
	defer srv.Close()

	t.Setenv(envs.KHReportingURL, srv.URL+"/check")
	t.Setenv(envs.KHRunUUID, "abc")

	err := ReportFailure([]string{"boom"})
	if err != nil {
		t.Fatalf("expected the retry to deliver the report, got: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(bodies))
	}
	for i, b := range bodies {
		if b != bodies[0] || b == "" {
			t.Fatalf("request %d body %q differs from first body %q", i, b, bodies[0])
		}
	}
}

// TestReportGivesUpOnUnresponsiveServer verifies a report to a server that never answers fails
// within the retry window instead of hanging.
func TestReportGivesUpOnUnresponsiveServer(t *testing.T) {
	origAttempt, origElapsed := reportAttemptTimeout, maxElapsedTime
	reportAttemptTimeout, maxElapsedTime = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { reportAttemptTimeout, maxElapsedTime = origAttempt, origElapsed })

	// the server accepts the request and never responds until the client gives up
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	// runs before srv.Close, so a regression fails the test instead of hanging it
	t.Cleanup(func() { close(release) })

	t.Setenv(envs.KHReportingURL, srv.URL+"/check")
	t.Setenv(envs.KHRunUUID, "test-uuid")

	done := make(chan error, 1)
	go func() { done <- ReportSuccess() }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error from an unresponsive server, got nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the report did not give up on an unresponsive server")
	}
}

// TestReportRejectedStatus verifies a report kuberhealthy rejects is returned as an error with its
// status code, and that only server errors and throttling are retried.
func TestReportRejectedStatus(t *testing.T) {
	origElapsed := maxElapsedTime
	maxElapsedTime = 2 * time.Second
	t.Cleanup(func() { maxElapsedTime = origElapsed })

	reporters := map[string]func() error{
		"success": ReportSuccess,
		"failure": func() error { return ReportFailure([]string{"boom"}) },
	}
	tests := []struct {
		name    string
		status  int
		retried bool
	}{
		{name: "bad request", status: http.StatusBadRequest},
		{name: "report after timeout", status: http.StatusGone},
		{name: "unsupported media type", status: http.StatusUnsupportedMediaType},
		{name: "throttled", status: http.StatusTooManyRequests, retried: true},
		{name: "server error", status: http.StatusServiceUnavailable, retried: true},
	}

	for reporterName, report := range reporters {
		for _, tc := range tests {
			t.Run(reporterName+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				calls := 0
				// reject every attempt so a retried status keeps failing until the window closes
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					calls++
					mu.Unlock()
					w.WriteHeader(tc.status)
				}))
				t.Cleanup(srv.Close)

				t.Setenv(envs.KHReportingURL, srv.URL+"/check")
				t.Setenv(envs.KHRunUUID, "test-uuid")

				assertStatusError(t, report(), tc.status)

				mu.Lock()
				defer mu.Unlock()
				if !tc.retried && calls != 1 {
					t.Fatalf("expected 1 request for status %d, got %d", tc.status, calls)
				}
				if tc.retried && calls < 2 {
					t.Fatalf("expected status %d to be retried, got %d requests", tc.status, calls)
				}
			})
		}
	}
}

// TestReportRejectedStatusCloseError verifies a failure to close the response body does not hide
// the rejected status or turn the rejection into a retry.
func TestReportRejectedStatusCloseError(t *testing.T) {
	origElapsed := maxElapsedTime
	maxElapsedTime = 2 * time.Second
	t.Cleanup(func() { maxElapsedTime = origElapsed })

	for _, status := range []int{http.StatusBadRequest, http.StatusGone, http.StatusUnsupportedMediaType} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rt := &closeErrorTransport{status: status}
			origTransport := http.DefaultTransport
			http.DefaultTransport = rt
			t.Cleanup(func() { http.DefaultTransport = origTransport })

			t.Setenv(envs.KHReportingURL, "http://kuberhealthy.invalid/check")
			t.Setenv(envs.KHRunUUID, "test-uuid")

			assertStatusError(t, ReportFailure([]string{"boom"}), status)
			if rt.calls != 1 {
				t.Fatalf("expected 1 request for status %d, got %d", status, rt.calls)
			}
		})
	}
}

// assertStatusError fails the test unless err reports the given HTTP status code.
func assertStatusError(t *testing.T, err error, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error for status %d, got nil", status)
	}
	if want := fmt.Sprintf("[%d]", status); !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain status %s", err, want)
	}
}

// closeErrorTransport answers every request with a fixed status and a body that fails to close.
type closeErrorTransport struct {
	status int
	calls  int
}

func (c *closeErrorTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	return &http.Response{
		StatusCode: c.status,
		Status:     fmt.Sprintf("%d %s", c.status, http.StatusText(c.status)),
		Body:       closeErrorBody{Reader: strings.NewReader("")},
		Request:    r,
	}, nil
}

// closeErrorBody is a response body whose Close always fails.
type closeErrorBody struct {
	io.Reader
}

func (closeErrorBody) Close() error {
	return errors.New("close failed")
}
