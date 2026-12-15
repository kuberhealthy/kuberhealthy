package kuberhealthy

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/envs"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestCheckPodSpec builds a pod from a check and asserts metadata and ownership are populated.
func TestCheckPodSpec(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-check",
			Namespace: "example-ns",
			UID:       types.UID("abc123"),
		},
		Status: khapi.HealthCheckStatus{
			LastRunUnix: time.Date(2026, 1, 14, 5, 0, 0, 0, time.UTC).Unix(),
		},
		Spec: khapi.HealthCheckSpec{
			ExtraLabels:      map[string]string{"extra": "label"},
			ExtraAnnotations: map[string]string{"anno": "value"},
			PodSpec: khapi.CheckPodSpec{
				Metadata: &khapi.CheckPodMetadata{
					Labels:      map[string]string{"metaLabel": "metaVal"},
					Annotations: map[string]string{"metaAnno": "metaVal"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.SetReportingURL("http://example.com/check")

	pod := kh.CheckPodSpec(check)

	uuid, err := kh.getCurrentUUID(types.NamespacedName{Namespace: check.Namespace, Name: check.Name})
	require.NoError(t, err)

	require.Equal(t, check.Namespace, pod.Namespace)
	require.True(t, strings.HasPrefix(pod.Name, check.Name+"-"))
	require.Equal(t, check.Spec.PodSpec.Spec.RestartPolicy, pod.Spec.RestartPolicy)
	require.Len(t, pod.Spec.Containers, 1)
	c := pod.Spec.Containers[0]
	require.Equal(t, check.Spec.PodSpec.Spec.Containers[0].Image, c.Image)
	requireEnvVar(t, c.Env, envs.KHReportingURL, kh.ReportingURL)
	requireEnvVar(t, c.Env, envs.KHRunUUID, uuid)
	requireEnvVar(t, c.Env, envs.KHDeadline, strconv.FormatInt(check.Status.LastRunUnix+int64(defaultRunTimeout.Seconds()), 10))
	requireEnvVarFieldRef(t, c.Env, envs.KHPodNamespace, "metadata.namespace")

	require.Equal(t, "kuberhealthy", pod.Annotations["createdBy"])
	require.Equal(t, uuid, pod.Annotations[runUUIDLabel])
	require.NotEmpty(t, pod.Annotations["createdTime"])
	require.Equal(t, check.Name, pod.Annotations["kuberhealthyCheckName"])

	require.Equal(t, check.Name, pod.Labels[primaryCheckLabel])
	require.Equal(t, uuid, pod.Labels[runUUIDLabel])
	require.Equal(t, "label", pod.Labels["extra"])
	require.Equal(t, "metaVal", pod.Labels["metaLabel"])
	require.Equal(t, "value", pod.Annotations["anno"])
	require.Equal(t, "metaVal", pod.Annotations["metaAnno"])

	require.Len(t, pod.OwnerReferences, 1)
	owner := pod.OwnerReferences[0]
	require.Equal(t, check.Name, owner.Name)
	require.Equal(t, check.UID, owner.UID)
	require.Equal(t, khapi.GroupVersion.String(), owner.APIVersion)
	require.Equal(t, "HealthCheck", owner.Kind)
	require.NotNil(t, owner.Controller)
	require.True(t, *owner.Controller)
	require.NotNil(t, owner.BlockOwnerDeletion)
	require.True(t, *owner.BlockOwnerDeletion)
}

// requireEnvVar asserts the provided env var exists with the expected value.
func requireEnvVar(t *testing.T, env []corev1.EnvVar, name, val string) {
	t.Helper()
	for i := range env {
		if env[i].Name == name {
			require.Equal(t, val, env[i].Value)
			return
		}
	}
	t.Fatalf("env var %s not set", name)
}

// requireEnvVarFieldRef asserts the provided env var exists with the expected field reference.
func requireEnvVarFieldRef(t *testing.T, env []corev1.EnvVar, name, fieldPath string) {
	t.Helper()
	// Scan for the expected environment variable by name.
	for i := range env {
		if env[i].Name == name {
			// Ensure the env var uses a field reference with the expected path.
			require.NotNil(t, env[i].ValueFrom)
			require.NotNil(t, env[i].ValueFrom.FieldRef)
			require.Equal(t, fieldPath, env[i].ValueFrom.FieldRef.FieldPath)
			return
		}
	}
	// Fail the test if the expected env var was not injected.
	t.Fatalf("env var %s not set", name)
}

// startLeaderTasksForTest transitions the controller into leader mode for tests that exercise leader-only behavior.
func startLeaderTasksForTest(t *testing.T, kh *Kuberhealthy) {
	t.Helper()

	// Start the base controller context before enabling leader-only loops.
	err := kh.StartBase(context.Background(), nil)
	require.NoError(t, err)

	// Start the leader-only tasks so StartCheck and scheduling are allowed.
	err = kh.StartLeaderTasks(context.Background())
	require.NoError(t, err)

	t.Cleanup(func() {
		// Stop leader tasks so background goroutines do not leak across tests.
		kh.Stop()
	})
}

// TestIsStarted verifies that IsStarted reflects the running state of Kuberhealthy.
func TestIsStarted(t *testing.T) {
	t.Parallel()
	kh := &Kuberhealthy{running: true}
	require.True(t, kh.IsStarted())
	kh.running = false
	require.False(t, kh.IsStarted())
}

// TestSetFreshUUID ensures a new UUID is written to the check status.
func TestSetFreshUUID(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "uuid-check",
			Namespace:       "default",
			ResourceVersion: "1",
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)

	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	require.NoError(t, kh.setFreshUUID(nn))

	fetched, err := kh.readCheck(nn)
	require.NoError(t, err)
	require.NotEmpty(t, fetched.CurrentUUID())
}

// TestSetFreshUUIDRetriesOnConflict ensures a conflict while updating the check status is retried
// instead of failing the start until the next scheduled run.
func TestSetFreshUUIDRetriesOnConflict(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "uuid-conflict-check",
			Namespace:       "default",
			ResourceVersion: "1",
		},
	}

	// fail the first status update with a conflict, as if something else updated the check in between
	updates := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				updates++
				if updates == 1 {
					return apierrors.NewConflict(schema.GroupResource{Group: khapi.GroupVersion.Group, Resource: "healthchecks"}, obj.GetName(), errors.New("object was modified"))
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).Build()
	kh := New(context.Background(), cl)

	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	require.NoError(t, kh.setFreshUUID(nn))
	require.Equal(t, 2, updates)

	fetched, err := kh.readCheck(nn)
	require.NoError(t, err)
	require.NotEmpty(t, fetched.CurrentUUID())
}

// TestStartCheckCreatesPodInCheckNamespace verifies StartCheck creates a pod in the same namespace as the check.
func TestStartCheckCreatesPodInCheckNamespace(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ns-check",
			Namespace: "check-ns",
		},
		Spec: khapi.HealthCheckSpec{
			PodSpec: khapi.CheckPodSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.SetReportingURL("http://example.com")
	kh.leaderMu.Lock()
	kh.leaderRunning = true
	kh.leaderContext = context.Background()
	kh.leaderMu.Unlock()

	require.NoError(t, kh.StartCheck(check))

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
	require.Equal(t, check.Namespace, pods.Items[0].Namespace)
}

// TestStartCheckPodCreationFailureClearsRunState ensures that a pod creation failure marks the check as failed and
// leaves it ready for the next scheduler attempt.
func TestStartCheckPodCreationFailureClearsRunState(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "create-failure-check",
			Namespace: "default",
		},
		Spec: khapi.HealthCheckSpec{
			PodSpec: khapi.CheckPodSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}

	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	client := &toggleCreateClient{Client: baseClient, failCreates: true}
	kh := New(context.Background(), client)
	kh.SetReportingURL("http://example.com")
	kh.leaderMu.Lock()
	kh.leaderRunning = true
	kh.leaderContext = context.Background()
	kh.leaderMu.Unlock()

	err := kh.StartCheck(check)
	require.Error(t, err)

	namespacedName := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	stored, getErr := khapi.GetCheck(context.Background(), client, namespacedName)
	require.NoError(t, getErr)
	require.Empty(t, stored.CurrentUUID())
	require.False(t, stored.Status.OK)
	require.Len(t, stored.Status.Errors, 1)
	require.Contains(t, stored.Status.Errors[0], "failed to create check pod")
	require.Equal(t, 1, stored.Status.ConsecutiveFailures)

	client.failCreates = false
	refreshed, getErr := khapi.GetCheck(context.Background(), client, namespacedName)
	require.NoError(t, getErr)
	require.NoError(t, kh.StartCheck(refreshed))

	postRun, getErr := khapi.GetCheck(context.Background(), client, namespacedName)
	require.NoError(t, getErr)
	require.NotEmpty(t, postRun.CurrentUUID())
}

// TestStartCheckCanRunAgainAfterRelease verifies the start guard is released when a run completes.
func TestStartCheckCanRunAgainAfterRelease(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "release-check",
			Namespace: "default",
		},
		Spec: khapi.HealthCheckSpec{
			PodSpec: khapi.CheckPodSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.SetReportingURL("http://example.com")
	kh.leaderMu.Lock()
	kh.leaderRunning = true
	kh.leaderContext = context.Background()
	kh.leaderMu.Unlock()

	namespacedName := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}

	require.NoError(t, kh.StartCheck(check))

	reported, err := kh.readCheck(namespacedName)
	require.NoError(t, err)
	reported.Status.CurrentUUID = ""
	require.NoError(t, khapi.UpdateCheck(context.Background(), cl, reported))

	kh.ReleaseCheckStart(namespacedName)

	refreshed, err := kh.readCheck(namespacedName)
	require.NoError(t, err)
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 2)
}

// TestStartCheckLastRunFailureReleasesStartGuard verifies that a post-pod-create
// status update failure cannot permanently block future starts.
func TestStartCheckLastRunFailureReleasesStartGuard(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("last-run-failure")
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	client := &failingStatusUpdateClient{Client: baseClient, failStatusUpdateOn: 2}
	kh := newLeaderForStartCheckTest(client)

	err := kh.StartCheck(check)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unable to set check start time")

	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	resetCheckCurrentUUID(t, baseClient, nn)

	refreshed, getErr := khapi.GetCheck(context.Background(), client, nn)
	require.NoError(t, getErr)
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, client.List(context.Background(), pods))
	require.Len(t, pods.Items, 2)
}

// TestStartCheckRefreshFailureReleasesStartGuard verifies that failing to refresh
// the check before arming the timeout watcher cannot leak the start guard.
func TestStartCheckRefreshFailureReleasesStartGuard(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("refresh-failure")
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	client := &failingGetClient{Client: baseClient, failGetOn: 4}
	kh := newLeaderForStartCheckTest(client)

	err := kh.StartCheck(check)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to refresh check")

	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	resetCheckCurrentUUID(t, baseClient, nn)

	refreshed, getErr := khapi.GetCheck(context.Background(), client, nn)
	require.NoError(t, getErr)
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, client.List(context.Background(), pods))
	require.Len(t, pods.Items, 2)
}

// TestHandleUpdateReleasesStartGuardWhenCurrentUUIDCleared verifies that the controller releases its
// in-memory start guard when it observes another replica clearing CurrentUUID.
func TestHandleUpdateReleasesStartGuardWhenCurrentUUIDCleared(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "uuid-cleared-check",
			Namespace: "default",
		},
		Spec: khapi.HealthCheckSpec{
			PodSpec: khapi.CheckPodSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.SetReportingURL("http://example.com")
	kh.leaderMu.Lock()
	kh.leaderRunning = true
	kh.leaderContext = context.Background()
	kh.leaderMu.Unlock()

	namespacedName := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}

	require.NoError(t, kh.StartCheck(check))

	oldCheck, err := kh.readCheck(namespacedName)
	require.NoError(t, err)
	require.NotEmpty(t, oldCheck.CurrentUUID())

	completedCheck := oldCheck.DeepCopy()
	completedCheck.Status.CurrentUUID = ""
	require.NoError(t, khapi.UpdateCheck(context.Background(), cl, completedCheck))

	kh.handleUpdate(context.Background(), oldCheck, completedCheck)

	refreshed, err := kh.readCheck(namespacedName)
	require.NoError(t, err)
	require.Empty(t, refreshed.CurrentUUID())
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 2)
}

// toggleCreateClient wraps a controller-runtime client and injects pod creation failures when requested.
type toggleCreateClient struct {
	client.Client
	failCreates bool
}

// Create overrides the embedded client's behavior, returning an injected error for pods when failCreates is true.
func (c *toggleCreateClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.failCreates {
		if _, ok := obj.(*corev1.Pod); ok {
			return errors.New("injected pod creation failure")
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

type failingStatusUpdateClient struct {
	client.Client
	failStatusUpdateOn int
	statusUpdates      int
}

func (c *failingStatusUpdateClient) Status() client.SubResourceWriter {
	return &failingStatusWriter{delegate: c.Client.Status(), client: c}
}

type failingStatusWriter struct {
	delegate client.SubResourceWriter
	client   *failingStatusUpdateClient
}

func (w *failingStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return w.delegate.Create(ctx, obj, subResource, opts...)
}

func (w *failingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.client.statusUpdates++
	if w.client.statusUpdates == w.client.failStatusUpdateOn {
		return errors.New("injected status update failure")
	}
	return w.delegate.Update(ctx, obj, opts...)
}

func (w *failingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.delegate.Patch(ctx, obj, patch, opts...)
}

func (w *failingStatusWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return w.delegate.Apply(ctx, obj, opts...)
}

type failingGetClient struct {
	client.Client
	failGetOn int
	gets      int
}

func (c *failingGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	if c.gets == c.failGetOn {
		return errors.New("injected get failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func newLeaderForStartCheckTest(cl client.Client) *Kuberhealthy {
	kh := New(context.Background(), cl)
	kh.SetReportingURL("http://example.com")
	kh.leaderMu.Lock()
	kh.leaderRunning = true
	kh.leaderContext = context.Background()
	kh.leaderMu.Unlock()
	return kh
}

func newStartGuardTestCheck(name string) *khapi.HealthCheck {
	return &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: khapi.HealthCheckSpec{
			PodSpec: khapi.CheckPodSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test",
						Image: "busybox",
					}},
				},
			},
		},
	}
}

func resetCheckCurrentUUID(t *testing.T, cl client.Client, nn types.NamespacedName) {
	t.Helper()

	check, err := khapi.GetCheck(context.Background(), cl, nn)
	require.NoError(t, err)
	check.Status.CurrentUUID = ""
	require.NoError(t, cl.Status().Update(context.Background(), check))
}

// TestScheduleStartsCheck confirms that scheduleChecks triggers a run when a check is due.
func TestScheduleStartsCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping schedule check test in short mode")
	}
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kuberhealthy.github.io/v2",
		"kind":       "HealthCheck",
		"metadata": map[string]interface{}{
			"name":            "sched-check",
			"namespace":       "default",
			"resourceVersion": "1",
		},
		"spec": map[string]interface{}{
			"runInterval": "1s",
			"podSpec": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "test", "image": "busybox"},
					},
				},
			},
		},
	}}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := newLeaderForStartCheckTest(cl)

	delay := kh.scheduleChecks(context.Background())
	require.Equal(t, minimumScheduleInterval, delay)

	fetched := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "sched-check", Namespace: "default"}, fetched))
	require.NotEmpty(t, fetched.CurrentUUID())
	require.NotZero(t, fetched.Status.LastRunUnix)
}

// TestCheckRunTimesOutAfterDeadline ensures the timeout watcher marks checks as failed after the grace period.
func TestCheckRunTimesOutAfterDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping timeout watcher test in short mode")
	}

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	timeout := 500 * time.Millisecond
	start := time.Now()

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "timeout-watcher",
			Namespace:       "default",
			ResourceVersion: "1",
		},
		Spec: khapi.HealthCheckSpec{
			Timeout: &metav1.Duration{Duration: timeout},
		},
		Status: khapi.HealthCheckStatus{
			LastRunUnix: start.Unix(),
			CurrentUUID: "run-1",
			OK:          true,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.Recorder = record.NewFakeRecorder(1)

	kh.startTimeoutWatcher(context.Background(), check.DeepCopy())

	time.Sleep(timeout + timeoutGracePeriod + 300*time.Millisecond)

	updated := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "timeout-watcher"}, updated))
	require.False(t, updated.Status.OK)
	require.Len(t, updated.Status.Errors, 1)
	require.Contains(t, updated.Status.Errors[0], "timed out")
	require.Equal(t, 1, updated.Status.ConsecutiveFailures)
	require.Empty(t, updated.CurrentUUID())

	events := waitForEvents(t, kh.Recorder.(*record.FakeRecorder).Events, 1)
	require.Contains(t, events[0], "CheckRunTimedOut")
}

// TestTimeoutWatcherSkipsCompletedRun ensures the watcher exits quietly when the run finishes before the deadline.
func TestTimeoutWatcherSkipsCompletedRun(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping timeout watcher completion test in short mode")
	}

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	timeout := 500 * time.Millisecond
	start := time.Now()

	check := &khapi.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "timeout-complete",
			Namespace:       "default",
			ResourceVersion: "1",
		},
		Spec: khapi.HealthCheckSpec{
			Timeout: &metav1.Duration{Duration: timeout},
		},
		Status: khapi.HealthCheckStatus{
			LastRunUnix: start.Unix(),
			CurrentUUID: "run-2",
			OK:          true,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)
	kh.Recorder = record.NewFakeRecorder(1)

	kh.startTimeoutWatcher(context.Background(), check.DeepCopy())

	// simulate a successful report by clearing the UUID before the timeout expires
	completed := check.DeepCopy()
	completed.Status.CurrentUUID = ""
	require.NoError(t, cl.Status().Update(context.Background(), completed))

	time.Sleep(timeout + timeoutGracePeriod + 300*time.Millisecond)

	updated := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "timeout-complete"}, updated))
	require.True(t, updated.Status.OK)
	require.Empty(t, updated.Status.Errors)
	require.Empty(t, updated.CurrentUUID())

	select {
	case e := <-kh.Recorder.(*record.FakeRecorder).Events:
		t.Fatalf("unexpected event emitted: %s", e)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestScheduleSkipsWhenNotDue ensures scheduleChecks leaves checks untouched if their interval has not elapsed.
func TestScheduleSkipsWhenNotDue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping schedule skip test in short mode")
	}
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	last := time.Now().Unix()
	check := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kuberhealthy.github.io/v2",
		"kind":       "HealthCheck",
		"metadata": map[string]interface{}{
			"name":            "skip-check",
			"namespace":       "default",
			"resourceVersion": "1",
		},
		"spec": map[string]interface{}{
			"runInterval": "1h",
			"podSpec": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "test", "image": "busybox"},
					},
				},
			},
		},
		"status": map[string]interface{}{
			"lastRunUnix": last,
		},
	}}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)

	delay := kh.scheduleChecks(context.Background())

	fetched := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "skip-check", Namespace: "default"}, fetched))
	require.Empty(t, fetched.CurrentUUID())
	require.Equal(t, last, fetched.Status.LastRunUnix)
	require.GreaterOrEqual(t, delay, time.Duration(0))
}

// TestScheduleReturnsRemainingDelay ensures scheduleChecks returns the time remaining until the next run when a check is not yet due.
func TestScheduleReturnsRemainingDelay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping schedule delay test in short mode")
	}
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	remaining := 5 * time.Second
	runInterval := 15 * time.Second
	lastRun := time.Now().Add(-(runInterval - remaining)).Unix()

	check := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kuberhealthy.github.io/v2",
		"kind":       "HealthCheck",
		"metadata": map[string]interface{}{
			"name":            "delay-check",
			"namespace":       "default",
			"resourceVersion": "1",
		},
		"spec": map[string]interface{}{
			"runInterval": runInterval.String(),
			"podSpec": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "test", "image": "busybox"},
					},
				},
			},
		},
		"status": map[string]interface{}{
			"lastRunUnix": lastRun,
		},
	}}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	kh := New(context.Background(), cl)

	delay := kh.scheduleChecks(context.Background())
	require.GreaterOrEqual(t, delay, remaining-time.Second)
	require.LessOrEqual(t, delay, remaining+time.Second)
}

// TestScheduleLoopStopsOnStop verifies that Stop halts the scheduling loop.
func TestScheduleLoopStopsOnStop(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping schedule loop stop test in short mode")
	}
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	kh := New(context.Background(), cl)
	require.NoError(t, kh.Start(context.Background(), nil))
	// ensure loop has started
	time.Sleep(50 * time.Millisecond)

	kh.Stop()
	// give loop time to exit
	time.Sleep(50 * time.Millisecond)

	kh.loopMu.Lock()
	running := kh.loopRunning
	kh.loopMu.Unlock()
	require.False(t, running)
}

// TestWakeSchedulerRescansPendingTimer verifies that the schedule loop rescans the HealthChecks when
// woken, so a check added while the loop sleeps on a long timer is not left waiting for that timer.
func TestWakeSchedulerRescansPendingTimer(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	// Start with a single check that already ran, so the loop arms a long timer.
	longCheck := newStartGuardTestCheck("long-interval")
	longCheck.Spec.RunInterval = &metav1.Duration{Duration: 24 * time.Hour}
	longCheck.Status.LastRunUnix = time.Now().Unix()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(longCheck).WithStatusSubresource(longCheck).Build()
	kh := newLeaderForStartCheckTest(cl)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go kh.startScheduleLoop(ctx)

	// Give the loop time to run its first scan and arm the 24h timer.
	time.Sleep(200 * time.Millisecond)

	// Add a never-run check; without a wake the loop would not notice it for 24h.
	newCheck := newStartGuardTestCheck("new-check")
	newCheck.Spec.RunInterval = &metav1.Duration{Duration: 5 * time.Minute}
	require.NoError(t, cl.Create(context.Background(), newCheck))
	kh.WakeScheduler()

	nn := types.NamespacedName{Name: "new-check", Namespace: "default"}
	require.Eventually(t, func() bool {
		fetched, err := khapi.GetCheck(context.Background(), cl, nn)
		if err != nil {
			return false
		}
		return fetched.CurrentUUID() != ""
	}, 5*time.Second, 50*time.Millisecond)
}

func TestScheduleChecksSingleRunRunsOnceAndDoesNotReschedule(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	singleCheck := newStartGuardTestCheck("single-run-once")
	singleCheck.Spec.SingleRun = true
	singleCheck.Spec.RunInterval = &metav1.Duration{Duration: time.Second}

	failedSingle := newStartGuardTestCheck("single-run-failed")
	failedSingle.Spec.SingleRun = true
	failedSingle.Spec.RunInterval = &metav1.Duration{Duration: time.Second}
	failedSingle.Status.FailureCount = 1
	failedSingle.Status.LastRunUnix = time.Now().Add(-time.Hour).Unix()
	failedSingle.Status.LastFailureUnix = time.Now().Add(-time.Hour).Unix()

	periodicCheck := newStartGuardTestCheck("periodic-check")
	periodicCheck.Spec.RunInterval = &metav1.Duration{Duration: time.Second}
	periodicCheck.Status.LastRunUnix = time.Now().Add(-time.Hour).Unix()

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(singleCheck, failedSingle, periodicCheck).WithStatusSubresource(singleCheck, failedSingle, periodicCheck).Build()
	kh := newLeaderForStartCheckTest(cl)

	kh.scheduleChecks(context.Background())

	fetchedSingle := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "single-run-once", Namespace: "default"}, fetchedSingle))
	require.NotEmpty(t, fetchedSingle.CurrentUUID())
	require.NotZero(t, fetchedSingle.Status.LastRunUnix)

	fetchedFailedSingle := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "single-run-failed", Namespace: "default"}, fetchedFailedSingle))
	require.Empty(t, fetchedFailedSingle.CurrentUUID())

	fetchedPeriodic := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "periodic-check", Namespace: "default"}, fetchedPeriodic))
	require.NotEmpty(t, fetchedPeriodic.CurrentUUID())

	// Simulate the single-run check completing well before the next runInterval elapses.
	fetchedSingle.Status.CurrentUUID = ""
	fetchedSingle.Status.SuccessCount = 1
	fetchedSingle.Status.LastOKUnix = time.Now().Add(-time.Hour).Unix()
	fetchedSingle.Status.LastRunUnix = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, cl.Status().Update(context.Background(), fetchedSingle))
	kh.finishStartCheck(types.NamespacedName{Name: "single-run-once", Namespace: "default"})

	podsBefore := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), podsBefore))
	require.Len(t, podsBefore.Items, 2)

	kh.scheduleChecks(context.Background())

	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "single-run-once", Namespace: "default"}, fetchedSingle))
	require.Empty(t, fetchedSingle.CurrentUUID(), "completed singleRunOnly check must not be rescheduled")

	podsAfter := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), podsAfter))
	require.Len(t, podsAfter.Items, 2)
}

func TestHandleCreateSkipsAlreadyRunSingleRunCheckOnLeaderRestart(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	alreadyRan := newStartGuardTestCheck("single-run-finished")
	alreadyRan.Spec.SingleRun = true
	alreadyRan.Status.LastRunUnix = time.Now().Add(-time.Hour).Unix()
	alreadyRan.Status.SuccessCount = 1

	neverRan := newStartGuardTestCheck("single-run-fresh")
	neverRan.Spec.SingleRun = true

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(alreadyRan, neverRan).WithStatusSubresource(alreadyRan, neverRan).Build()
	kh := newLeaderForStartCheckTest(cl)

	kh.handleCreate(context.Background(), alreadyRan.DeepCopy())

	fetchedAlready := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "single-run-finished", Namespace: "default"}, fetchedAlready))
	require.Empty(t, fetchedAlready.CurrentUUID(), "already-executed singleRunOnly check must not restart on leader failover")

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Empty(t, pods.Items)

	kh.handleCreate(context.Background(), neverRan.DeepCopy())

	fetchedFresh := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "single-run-fresh", Namespace: "default"}, fetchedFresh))
	require.NotEmpty(t, fetchedFresh.CurrentUUID())

	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
}

func TestHandleCreateSkipsStalePreRunSnapshotAfterSingleRunCompletion(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("single-run-stale-add")
	check.Spec.SingleRun = true
	check.Finalizers = []string{khCheckFinalizer}
	preRunSnapshot := check.DeepCopy()

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).Build()
	kh := newLeaderForStartCheckTest(cl)

	// Run and complete the check via scheduleChecks before the queued informer Add arrives.
	kh.scheduleChecks(context.Background())

	nn := types.NamespacedName{Name: "single-run-stale-add", Namespace: "default"}
	stored := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, stored))
	require.NotEmpty(t, stored.CurrentUUID())

	stored.Status.CurrentUUID = ""
	stored.Status.SuccessCount = 1
	stored.Status.LastOKUnix = time.Now().Unix()
	require.NoError(t, cl.Status().Update(context.Background(), stored))
	kh.finishStartCheck(nn)

	// Replaying the pre-run Add snapshot must check persisted status when claiming the UUID.
	kh.handleCreate(context.Background(), preRunSnapshot)

	require.NoError(t, cl.Get(context.Background(), nn, stored))
	require.Empty(t, stored.CurrentUUID(), "stale pre-run Add must not assign a second UUID after completion")

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
}

func TestClaimCheckUUIDConflictRetryStopsWhenSingleRunExecuted(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))

	check := newStartGuardTestCheck("single-run-conflict")
	check.Spec.SingleRun = true

	updates := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				updates++
				if updates == 1 {
					// Simulate another writer persisting a completed run before returning a conflict.
					stored := &khapi.HealthCheck{}
					nn := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
					if err := c.Get(ctx, nn, stored); err == nil {
						stored.Status.LastRunUnix = time.Now().Unix()
						stored.Status.SuccessCount = 1
						_ = c.SubResource(subResourceName).Update(ctx, stored)
					}
					return apierrors.NewConflict(schema.GroupResource{Group: khapi.GroupVersion.Group, Resource: "healthchecks"}, obj.GetName(), errors.New("object was modified"))
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).Build()
	kh := New(context.Background(), cl)

	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	err := kh.claimCheckUUID(nn, true)
	require.ErrorIs(t, err, errSingleRunAlreadyExecuted)
	require.Equal(t, 1, updates)

	fetched, err := kh.readCheck(nn)
	require.NoError(t, err)
	require.Empty(t, fetched.CurrentUUID())
}

func TestScheduleChecksSingleRunRetriesAfterPodCreateRejection(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("single-run-429-retry")
	check.Spec.SingleRun = true

	podCreates := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					podCreates++
					if podCreates == 1 {
						return apierrors.NewTooManyRequests("rate limited", 1)
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	kh := newLeaderForStartCheckTest(cl)

	kh.scheduleChecks(context.Background())

	nn := types.NamespacedName{Name: check.Name, Namespace: check.Namespace}
	afterRejection := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, afterRejection))
	require.Empty(t, afterRejection.CurrentUUID())
	require.Zero(t, afterRejection.Status.LastRunUnix)
	require.Equal(t, 1, afterRejection.Status.FailureCount)
	require.NotZero(t, afterRejection.Status.LastFailureUnix)

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Empty(t, pods.Items)

	// The next scheduler pass must retry and create the first pod.
	kh.scheduleChecks(context.Background())

	afterRetry := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, afterRetry))
	require.NotEmpty(t, afterRetry.CurrentUUID())
	require.NotZero(t, afterRetry.Status.LastRunUnix)

	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
}

func TestScheduleChecksSingleRunAdoptsPersistedPodOnCreateTimeout(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("single-run-create-timeout")
	check.Spec.SingleRun = true

	createCalls := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					createCalls++
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewTimeoutError("request timed out after persisting pod", 1)
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	kh := newLeaderForStartCheckTest(cl)

	kh.scheduleChecks(context.Background())
	require.Equal(t, 1, createCalls)

	nn := types.NamespacedName{Name: check.Name, Namespace: check.Namespace}
	afterTimeout := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, afterTimeout))
	require.NotEmpty(t, afterTimeout.CurrentUUID(), "persisted pod run claim must be preserved after create timeout")
	require.NotZero(t, afterTimeout.Status.LastRunUnix)
	firstUUID := afterTimeout.CurrentUUID()

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
	firstPodName := pods.Items[0].Name

	// Subsequent scheduler passes must not create a second pod.
	kh.scheduleChecks(context.Background())
	require.Equal(t, 1, createCalls)
	require.NoError(t, cl.Get(context.Background(), nn, afterTimeout))
	require.Equal(t, firstUUID, afterTimeout.CurrentUUID())
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
	require.Equal(t, firstPodName, pods.Items[0].Name)
}

func TestScheduleChecksSingleRunReconcilesPendingClaimAfterUncertainCreate(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("single-run-uncertain-reconcile")
	check.Spec.SingleRun = true

	createCalls := 0
	failLookup := true
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					createCalls++
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewTimeoutError("request timed out after persisting pod", 1)
				}
				return c.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod && failLookup {
					return apierrors.NewServerTimeout(corev1.Resource("pods"), "get", 1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	kh := newLeaderForStartCheckTest(cl)

	kh.scheduleChecks(context.Background())
	require.Equal(t, 1, createCalls)

	nn := types.NamespacedName{Name: check.Name, Namespace: check.Namespace}
	pending := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, pending))
	require.NotEmpty(t, pending.CurrentUUID(), "uncertain create must preserve UUID claim")
	require.Zero(t, pending.Status.LastRunUnix)
	firstUUID := pending.CurrentUUID()

	failLookup = false
	kh.scheduleChecks(context.Background())
	require.Equal(t, 1, createCalls, "reconciling existing pod by kh-run-uuid must not create a second pod")

	reconciled := &khapi.HealthCheck{}
	require.NoError(t, cl.Get(context.Background(), nn, reconciled))
	require.Equal(t, firstUUID, reconciled.CurrentUUID())
	require.NotZero(t, reconciled.Status.LastRunUnix)
}
