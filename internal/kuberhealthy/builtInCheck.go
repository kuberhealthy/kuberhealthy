package kuberhealthy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

// maxProbeBodyBytes limits how much of an HTTP response body is read when matching its content.
const maxProbeBodyBytes = 1 << 20

// builtInRun ties cancellation to one run, so stale cleanup cannot stop its replacement.
type builtInRun struct {
	uuid   string
	cancel context.CancelFunc
}

// startBuiltInCheck records the run start and runs the check's HTTP or TCP probe in a goroutine.
// It is the pod-less counterpart of the pod creation in StartCheck.
func (kh *Kuberhealthy) startBuiltInCheck(ctx context.Context, checkName types.NamespacedName, startTime time.Time) error {
	// persist the start time so timeout tracking and the UI see the run
	err := kh.setLastRunTime(checkName, startTime)
	if err != nil {
		kh.finishStartCheck(checkName)
		return fmt.Errorf("unable to set check start time: %w", err)
	}

	// Serialize registration with cancellation. A stop that already cleared the UUID
	// prevents registration; a later stop will find the registered cancellation.
	kh.builtInMu.Lock()
	check, err := kh.readCheck(checkName)
	if err != nil {
		kh.builtInMu.Unlock()
		kh.finishStartCheck(checkName)
		return fmt.Errorf("failed to refresh check %s after start: %w", checkName.String(), err)
	}
	if check.CurrentUUID() == "" {
		kh.builtInMu.Unlock()
		kh.finishStartCheck(checkName)
		return nil
	}

	// Include bookkeeping time in the probe budget, rather than starting a new timeout.
	timeout := kh.checkTimeoutDuration(check)
	probeCtx, cancel := context.WithDeadline(ctx, startTime.Add(timeout))
	if kh.builtInRuns == nil {
		kh.builtInRuns = make(map[types.NamespacedName]builtInRun)
	}
	if previous, exists := kh.builtInRuns[checkName]; exists {
		previous.cancel()
	}
	kh.builtInRuns[checkName] = builtInRun{uuid: check.CurrentUUID(), cancel: cancel}
	kh.builtInMu.Unlock()

	// note the run in the check's events like a pod start would be
	if kh.Recorder != nil {
		kh.Recorder.Eventf(check, corev1.EventTypeNormal, "ProbeStarted", "built-in probe started at %s", startTime.Format(time.RFC3339))
	}

	// run the probe in the background and keep the timeout watcher as a safety net
	go kh.runBuiltInCheck(probeCtx, check)
	kh.startTimeoutWatcher(ctx, check)
	return nil
}

// runBuiltInCheck runs the probe for one check run and stores the result on the check status.
func (kh *Kuberhealthy) runBuiltInCheck(ctx context.Context, check *khapi.HealthCheck) {
	// Release only this run's cancellation and start guard.
	checkName := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	defer kh.finishBuiltInCheck(checkName, check.CurrentUUID())

	// run the probe and time it
	started := time.Now()
	probeErr := runProbe(ctx, &check.Spec)
	duration := time.Since(started)

	// Stopped runs do not report; expired runs are failed by the timeout watcher.
	if ctx.Err() != nil {
		log.Infof("built-in check %s/%s stopped before it finished: %v", check.Namespace, check.Name, ctx.Err())
		return
	}

	// store the result the same way a checker pod report would be stored
	err := kh.recordBuiltInResult(checkName, check.CurrentUUID(), probeErr, duration)
	if err != nil {
		log.Errorf("built-in check %s/%s: failed to store result: %v", check.Namespace, check.Name, err)
		return
	}
}

// cancelBuiltInCheckLocked removes and cancels the requested run before StopCheck
// releases its start guard. The caller must hold builtInMu.
func (kh *Kuberhealthy) cancelBuiltInCheckLocked(checkName types.NamespacedName, uuid string) {
	run, exists := kh.builtInRuns[checkName]
	if exists && run.uuid == uuid {
		delete(kh.builtInRuns, checkName)
		run.cancel()
	}
}

// finishBuiltInCheck releases resources only while this run still owns the entry.
func (kh *Kuberhealthy) finishBuiltInCheck(checkName types.NamespacedName, uuid string) {
	kh.builtInMu.Lock()
	defer kh.builtInMu.Unlock()

	run, exists := kh.builtInRuns[checkName]
	if !exists || run.uuid != uuid {
		return
	}
	run.cancel()
	delete(kh.builtInRuns, checkName)
	kh.finishStartCheck(checkName)
}

// recordBuiltInResult writes a probe result to the check status and clears the run UUID.
// Results for a run that is no longer current are dropped.
func (kh *Kuberhealthy) recordBuiltInResult(checkName types.NamespacedName, uuid string, probeErr error, duration time.Duration) error {
	// retry on conflict so a concurrent status write does not lose the result
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return kh.applyBuiltInResult(checkName, uuid, probeErr, duration)
	})
}

// applyBuiltInResult reads the check, applies one probe result to its status and updates it.
func (kh *Kuberhealthy) applyBuiltInResult(checkName types.NamespacedName, uuid string, probeErr error, duration time.Duration) error {
	// read the current state of the check
	check, err := kh.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	// Apply the same UUID and deadline guard as checker pod reports, even before
	// the timeout watcher has had a chance to clear an expired run's UUID.
	if !kh.IsReportAllowed(check, uuid) {
		return nil
	}

	// apply the result and clear the UUID so the next run can be scheduled
	applyProbeResult(&check.Status, probeErr, time.Now())
	check.Status.LastRunDuration = duration
	check.Status.Namespace = check.Namespace
	check.SetCurrentUUID("")

	// store the status
	err = khapi.UpdateCheck(kh.controllerContext(), kh.CheckClient, check)
	if err != nil {
		return err
	}

	// record the completed run duration in the cumulative per-check histogram
	kh.RecordCheckExecutionDuration(check.Namespace, check.Name, duration)

	// Dropped results must not emit a misleading successful report event.
	kh.recordBuiltInEvent(check, probeErr)
	return nil
}

// applyProbeResult sets the OK flag, errors and counters on a status like a checker pod report does.
func applyProbeResult(status *khapi.HealthCheckStatus, probeErr error, now time.Time) {
	// a failed probe counts as a failed run
	if probeErr != nil {
		status.OK = false
		status.Errors = []string{probeErr.Error()}
		status.ConsecutiveFailures++
		status.FailureCount++
		status.LastFailureUnix = now.Unix()
		return
	}

	// a successful probe resets the failure streak
	status.OK = true
	status.Errors = nil
	status.ConsecutiveFailures = 0
	status.SuccessCount++
	status.LastOKUnix = now.Unix()
}

// recordBuiltInEvent emits an event with the probe result.
func (kh *Kuberhealthy) recordBuiltInEvent(check *khapi.HealthCheck, probeErr error) {
	// events are optional
	if kh.Recorder == nil {
		return
	}

	// report failures as warnings
	if probeErr != nil {
		kh.Recorder.Event(check, corev1.EventTypeWarning, "CheckReported", probeErr.Error())
		return
	}

	// report success
	kh.Recorder.Event(check, corev1.EventTypeNormal, "CheckReported", "check reported OK")
}

// runProbe runs the HTTP or TCP probe described by the spec.
func runProbe(ctx context.Context, spec *khapi.HealthCheckSpec) error {
	// a check can only describe one kind of probe
	if spec.HTTP != nil && spec.TCP != nil {
		return errors.New("only one of http or tcp can be set")
	}

	// run the HTTP probe
	if spec.HTTP != nil {
		return runHTTPProbe(ctx, spec.HTTP)
	}

	// run the TCP probe
	if spec.TCP != nil {
		return runTCPProbe(ctx, spec.TCP)
	}

	return errors.New("no http or tcp probe is set")
}

// runTCPProbe succeeds when a TCP connection to the address can be opened,
// and, with tls set, when a TLS handshake over it completes.
func runTCPProbe(ctx context.Context, probe *khapi.TCPCheck) error {
	// the TLS options do nothing without a handshake, so don't ignore them silently
	if !probe.TLS && (probe.ServerName != "" || probe.InsecureSkipVerify || probe.MinCertificateValidity != nil) {
		return errors.New("serverName, insecureSkipVerify and minCertificateValidity need tls: true")
	}

	// dial the address within the probe deadline
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", probe.Address)
	if err != nil {
		return fmt.Errorf("tcp connection to %s failed: %w", probe.Address, err)
	}

	// close the connection when the probe is done
	defer func() {
		closeErr := conn.Close()
		if closeErr != nil {
			log.Debugf("tcp probe: closing connection to %s: %v", probe.Address, closeErr)
		}
	}()

	// without tls, reachability is all we check
	if !probe.TLS {
		return nil
	}
	return runTLSHandshake(ctx, conn, probe)
}

// runTLSHandshake completes a TLS handshake over an open connection and checks the served certificates.
func runTLSHandshake(ctx context.Context, conn net.Conn, probe *khapi.TCPCheck) error {
	// verify against the configured name, or the host part of the address
	serverName := probe.ServerName
	if serverName == "" {
		host, _, err := net.SplitHostPort(probe.Address)
		if err != nil {
			return fmt.Errorf("invalid tcp address %s: %w", probe.Address, err)
		}
		serverName = host
	}

	// handshake within the probe deadline
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		InsecureSkipVerify: probe.InsecureSkipVerify, // #nosec G402 -- opt-in per check
	})
	err := tlsConn.HandshakeContext(ctx)
	if err != nil {
		return fmt.Errorf("tls handshake with %s failed: %w", probe.Address, err)
	}

	// check how long the served certificates stay valid
	state := tlsConn.ConnectionState()
	err = checkCertificateValidity(probe.MinCertificateValidity, &state, time.Now())
	if err != nil {
		return fmt.Errorf("tls %s: %w", probe.Address, err)
	}
	return nil
}

// setProbeHeaders adds the configured headers to the probe request. Go's HTTP client takes the
// Host header from req.Host and ignores req.Header["Host"], so a configured Host is applied there.
func setProbeHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		// the client never sends a Host entry from req.Header
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}

		// every other header goes on the request as configured
		req.Header.Set(k, v)
	}
}

// runHTTPProbe sends the request and checks the status code and body.
func runHTTPProbe(ctx context.Context, probe *khapi.HTTPCheck) error {
	// compile the body regex first so a bad pattern is reported clearly
	var bodyRegex *regexp.Regexp
	if probe.BodyRegex != "" {
		compiled, err := regexp.Compile(probe.BodyRegex)
		if err != nil {
			return fmt.Errorf("invalid bodyRegex: %w", err)
		}
		bodyRegex = compiled
	}

	// build the request
	method := probeMethod(probe)
	req, err := http.NewRequestWithContext(ctx, method, probe.URL, nil)
	if err != nil {
		return fmt.Errorf("invalid http request: %w", err)
	}
	setProbeHeaders(req, probe.Headers)

	// send the request and time how long the response headers take
	client := newProbeHTTPClient(probe.InsecureSkipVerify)
	defer client.CloseIdleConnections()
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s failed: %w", method, probe.URL, err)
	}
	defer resp.Body.Close()
	responseTime := time.Since(sent)

	// check how long the served certificates stay valid
	err = checkCertificateValidity(probe.MinCertificateValidity, resp.TLS, time.Now())
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, probe.URL, err)
	}

	// check how long the response took
	err = checkResponseTime(probe, responseTime)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, probe.URL, err)
	}

	// check the status code
	if !statusCodeExpected(probe.ExpectedStatusCodes, resp.StatusCode) {
		return fmt.Errorf("%s %s returned %d, expected %s", method, probe.URL, resp.StatusCode, describeExpectedCodes(probe.ExpectedStatusCodes))
	}

	// skip reading the body when nothing needs to match it
	if probe.BodyContains == "" && bodyRegex == nil {
		return nil
	}

	// read the body and match it
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if err != nil {
		return fmt.Errorf("%s %s: failed to read body: %w", method, probe.URL, err)
	}
	return matchBody(string(body), probe.BodyContains, bodyRegex)
}

// probeMethod returns the configured HTTP method or GET.
func probeMethod(probe *khapi.HTTPCheck) string {
	// default to GET
	if probe.Method == "" {
		return http.MethodGet
	}
	return strings.ToUpper(probe.Method)
}

// newProbeHTTPClient builds an HTTP client for one probe run.
func newProbeHTTPClient(insecureSkipVerify bool) *http.Client {
	// start from the default transport so proxy settings still apply
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecureSkipVerify, // #nosec G402 -- opt-in per check
	}
	return &http.Client{Transport: transport}
}

// statusCodeExpected reports whether the status code counts as success.
func statusCodeExpected(expected []int, code int) bool {
	// any 2xx code is fine when nothing is configured
	if len(expected) == 0 {
		return code >= 200 && code < 300
	}
	return slices.Contains(expected, code)
}

// describeExpectedCodes renders the expected status codes for an error message.
func describeExpectedCodes(expected []int) string {
	// the default is any 2xx code
	if len(expected) == 0 {
		return "2xx"
	}

	// list the configured codes
	parts := make([]string, 0, len(expected))
	for _, code := range expected {
		parts = append(parts, fmt.Sprintf("%d", code))
	}
	return strings.Join(parts, " or ")
}

// matchBody checks the response body against the configured string and regex.
func matchBody(body string, contains string, bodyRegex *regexp.Regexp) error {
	// check the plain substring
	if contains != "" && !strings.Contains(body, contains) {
		return fmt.Errorf("body did not contain %q", contains)
	}

	// check the regex
	if bodyRegex != nil && !bodyRegex.MatchString(body) {
		return fmt.Errorf("body did not match %q", bodyRegex.String())
	}
	return nil
}

// checkResponseTime fails when the response headers took longer than the configured maximum.
func checkResponseTime(probe *khapi.HTTPCheck, elapsed time.Duration) error {
	// nothing to check when no maximum is configured
	if probe.MaxResponseTime == nil {
		return nil
	}

	// a negative maximum would fail every response
	maxTime := probe.MaxResponseTime.Duration
	if maxTime < 0 {
		return fmt.Errorf("maxResponseTime must not be negative, got %s", maxTime)
	}

	// a response within the limit passes
	if elapsed <= maxTime {
		return nil
	}

	// report how slow the response was
	return fmt.Errorf("response took %s, which is more than maxResponseTime %s", elapsed.Round(time.Millisecond), maxTime)
}

// checkCertificateValidity fails when a certificate the server sent expires within the configured minimum validity.
func checkCertificateValidity(minCertificateValidity *metav1.Duration, state *tls.ConnectionState, now time.Time) error {
	// nothing to check when no minimum validity is configured
	if minCertificateValidity == nil {
		return nil
	}

	// a negative minimum would let every certificate pass, even an expired one
	if minCertificateValidity.Duration < 0 {
		return fmt.Errorf("minCertificateValidity must not be negative, got %s", minCertificateValidity.Duration)
	}

	// a minimum validity only makes sense for a TLS response
	if state == nil || len(state.PeerCertificates) == 0 {
		return errors.New("minCertificateValidity is set but the response was not served over TLS")
	}

	// the certificate that expires first in the chain clients use decides how long the endpoint stays usable
	cert := expiringCertificate(state)
	remaining := cert.NotAfter.Sub(now)
	minValidity := minCertificateValidity.Duration
	if remaining >= minValidity {
		return nil
	}

	// an expired certificate only gets here with insecureSkipVerify
	if remaining <= 0 {
		return fmt.Errorf("certificate %q expired at %s", cert.Subject.String(), cert.NotAfter.UTC().Format(time.RFC3339))
	}

	// report which certificate is about to expire and when
	return fmt.Errorf("certificate %q expires at %s, in %s, which is less than minCertificateValidity %s",
		cert.Subject.String(), cert.NotAfter.UTC().Format(time.RFC3339), remaining.Round(time.Second), minValidity)
}

// expiringCertificate returns the certificate whose expiry ends the endpoint's usable chain.
// A server can send certificates that verification never uses, like an old cross-signed
// intermediate, so once the chain was verified only the verified chains count. The endpoint
// stays usable while any verified chain is valid, so the chain that lasts longest decides.
// Without verification (insecureSkipVerify) every certificate the server sent is checked.
func expiringCertificate(state *tls.ConnectionState) *x509.Certificate {
	var latest *x509.Certificate
	for _, chain := range state.VerifiedChains {
		if len(chain) == 0 {
			continue
		}
		earliest := earliestExpiringCertificate(chain)
		if latest == nil || earliest.NotAfter.After(latest.NotAfter) {
			latest = earliest
		}
	}
	if latest != nil {
		return latest
	}
	return earliestExpiringCertificate(state.PeerCertificates)
}

// earliestExpiringCertificate returns the certificate of the chain with the earliest expiry.
func earliestExpiringCertificate(certs []*x509.Certificate) *x509.Certificate {
	// start from the leaf and keep the one that expires first
	earliest := certs[0]
	for _, cert := range certs[1:] {
		if cert.NotAfter.Before(earliest.NotAfter) {
			earliest = cert
		}
	}
	return earliest
}
