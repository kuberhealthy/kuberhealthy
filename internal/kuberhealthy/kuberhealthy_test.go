package kuberhealthy

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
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
	"k8s.io/client-go/util/retry"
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
			CurrentUUID: "pod-run",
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

// TestSetFreshUUID ensures a new UUID and start time are written to the check status.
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
	started := time.Now()
	previous, err := kh.setFreshUUID(nn, "test-run", started)
	require.NoError(t, err)
	require.Zero(t, previous)

	fetched, err := kh.readCheck(nn)
	require.NoError(t, err)
	require.NotEmpty(t, fetched.CurrentUUID())
	require.Equal(t, started.Unix(), fetched.Status.LastRunUnix)
	require.Equal(t, started.UnixMicro(), fetched.Status.CurrentRunStartUnixMicro)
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
	_, err := kh.setFreshUUID(nn, "test-run", time.Now())
	require.NoError(t, err)
	require.Equal(t, 2, updates)

	fetched, err := kh.readCheck(nn)
	require.NoError(t, err)
	require.NotEmpty(t, fetched.CurrentUUID())
}

// TestStartCheckCreatesPodInCheckNamespace verifies the namespace and timing metadata of new check pods.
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

	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// A pod that reports immediately must already have a persisted start time.
				pod := obj.(*corev1.Pod)
				stored, err := khapi.GetCheck(ctx, c, client.ObjectKeyFromObject(check))
				require.NoError(t, err)
				require.NotZero(t, stored.Status.LastRunUnix)
				require.Equal(t, stored.CurrentUUID(), pod.Labels[runUUIDLabel])
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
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

// TestPodCreationFailureRetriesOnConflict checks both outcomes of a competing status write.
func TestPodCreationFailureRetriesOnConflict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{name: "same run"},
		{name: "replacement run", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, khapi.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			check := newStartGuardTestCheck("create-conflict")
			previous := time.Now().Add(-time.Hour).Unix()
			check.Status.LastRunUnix = previous
			nn := client.ObjectKeyFromObject(check)
			replacement := time.Unix(previous+1800, 123000000)
			var kh *Kuberhealthy
			conflicted := false

			// Inject a conflict on the failure update, after the attempted start was persisted.
			onUpdate := func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if conflicted || obj.(*khapi.HealthCheck).Status.FailureCount == 0 {
					return c.SubResource(sub).Update(ctx, obj, opts...)
				}
				conflicted = true
				if tc.replace {
					active, err := khapi.GetCheck(ctx, c, nn)
					require.NoError(t, err)
					kh.ReleaseCheckStart(nn, active.CurrentUUID())
					require.True(t, kh.tryStartCheck(nn, "replacement"))
					active.SetCurrentUUID("replacement")
					active.Status.CurrentRunStartUnixMicro = replacement.UnixMicro()
					active.Status.LastRunUnix = replacement.Unix()
					require.NoError(t, khapi.UpdateCheck(ctx, c, active))
				}
				return apierrors.NewConflict(khapi.GroupVersion.WithResource("healthchecks").GroupResource(), check.Name, errors.New("concurrent update"))
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: onUpdate}).Build()
			kh = newLeaderForStartCheckTest(&toggleCreateClient{Client: cl, failCreates: true})
			require.ErrorContains(t, kh.StartCheck(check), "failed to create check pod")
			require.True(t, conflicted)

			// A stale cleanup must preserve both the replacement status and its local guard.
			stored, err := khapi.GetCheck(t.Context(), cl, nn)
			require.NoError(t, err)
			if tc.replace {
				require.Equal(t, "replacement", stored.CurrentUUID())
				require.Equal(t, replacement.UnixMicro(), stored.Status.CurrentRunStartUnixMicro)
				require.Equal(t, replacement.Unix(), stored.Status.LastRunUnix)
				require.Zero(t, stored.Status.FailureCount)
				require.False(t, kh.tryStartCheck(nn, "next"))
				return
			}
			require.Empty(t, stored.CurrentUUID())
			require.Zero(t, stored.Status.CurrentRunStartUnixMicro)
			require.Equal(t, previous, stored.Status.LastRunUnix)
			require.Equal(t, 1, stored.Status.FailureCount)
			require.True(t, kh.tryStartCheck(nn, "next"))
		})
	}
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
	require.Zero(t, stored.Status.LastRunUnix)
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
	runUUID := reported.CurrentUUID()
	reported.SetCurrentUUID("")
	require.NoError(t, khapi.UpdateCheck(context.Background(), cl, reported))

	kh.ReleaseCheckStart(namespacedName, runUUID)

	refreshed, err := kh.readCheck(namespacedName)
	require.NoError(t, err)
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, cl.List(context.Background(), pods))
	require.Len(t, pods.Items, 2)
}

// TestStartCheckStatusFailureReleasesStartGuard verifies a failed start update does not create a pod or block retries.
func TestStartCheckStatusFailureReleasesStartGuard(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	check := newStartGuardTestCheck("last-run-failure")
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(check).WithStatusSubresource(check).Build()
	client := &failingStatusUpdateClient{Client: baseClient, failStatusUpdateOn: 1}
	kh := newLeaderForStartCheckTest(client)

	err := kh.StartCheck(check)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unable to record check start")
	// A failed start write leaves the check and its pod list untouched.
	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	refreshed, getErr := khapi.GetCheck(context.Background(), client, nn)
	require.NoError(t, getErr)
	require.Empty(t, refreshed.CurrentUUID())
	require.Zero(t, refreshed.Status.LastRunUnix)
	require.NoError(t, kh.StartCheck(refreshed))

	pods := &corev1.PodList{}
	require.NoError(t, client.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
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
	client := &failingGetClient{Client: baseClient, failGetOn: 2}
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

// TestScheduleRetriesAfterRollbackUnavailable checks the next scheduler pass
// after both short and prolonged status outages using a virtual clock.
func TestScheduleRetriesAfterRollbackUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outage  int
		replace bool
	}{
		{name: "one unavailable status write", outage: 1},
		{name: "outage outlasts immediate retries", outage: retry.DefaultRetry.Steps + 1},
		{name: "replacement during outage", outage: retry.DefaultRetry.Steps, replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkScheduleAfterOutage(t, tc.outage, tc.replace)
			})
		})
	}
}

// checkScheduleAfterOutage injects failures only after the start has been persisted.
func checkScheduleAfterOutage(t *testing.T, outage int, replace bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, khapi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	check := newStartGuardTestCheck("rollback-unavailable")
	previous := time.Now().Add(-time.Hour).Unix()
	check.Status.LastRunUnix = previous
	key := client.ObjectKeyFromObject(check)

	// Allow the initial UUID write, then fail only rollback attempts.
	attempts := 0
	onUpdate := func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		status := obj.(*khapi.HealthCheck).Status
		if status.FailureCount > 0 && status.CurrentUUID == "" {
			attempts++
			if attempts <= outage {
				return apierrors.NewServiceUnavailable("status temporarily unavailable")
			}
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(check).WithStatusSubresource(check).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: onUpdate}).Build()
	pods := &toggleCreateClient{Client: cl, failCreates: true}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Use only the fake API inside the virtual clock.
	kh := &Kuberhealthy{
		Context: ctx, leaderContext: ctx, leaderRunning: true, CheckClient: pods,
		checkStarting:      make(map[types.NamespacedName]string),
		DefaultRunInterval: defaultRunInterval, DefaultCheckTimeout: defaultRunTimeout,
		ReportingURL: "http://example.com",
	}

	// A longer outage must wake the scheduler after background recovery.
	kh.scheduleChecks(ctx)
	if replace {
		// Replace the run before the delayed retry reads the status.
		synctest.Wait()
		active, err := khapi.GetCheck(ctx, cl, key)
		require.NoError(t, err)
		active.SetCurrentUUID("replacement")
		require.NoError(t, khapi.UpdateCheck(ctx, cl, active))
	}
	if outage >= retry.DefaultRetry.Steps {
		select {
		case <-kh.wakeChan():
		case <-time.After(10 * time.Second):
			t.Fatal("rollback did not wake the scheduler")
		}
	}

	stored, err := khapi.GetCheck(t.Context(), cl, key)
	require.NoError(t, err)
	if replace {
		require.Equal(t, "replacement", stored.CurrentUUID())
		require.Zero(t, stored.Status.FailureCount)
		require.Equal(t, outage, attempts)
		return
	}
	require.Equal(t, outage+1, attempts)
	require.Empty(t, stored.CurrentUUID())
	require.Zero(t, stored.Status.CurrentRunStartUnixMicro)
	require.Equal(t, previous, stored.Status.LastRunUnix)
	require.Equal(t, 1, stored.Status.FailureCount)

	// Exercise the scheduler's UUID and interval gates before creating a new pod.
	pods.failCreates = false
	kh.scheduleChecks(ctx)
	var created corev1.PodList
	require.NoError(t, cl.List(t.Context(), &created))
	require.Len(t, created.Items, 1)
}
