package kuberhealthy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kuberhealthy/kuberhealthy/v3/internal/envs"
	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicinformer "k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	k8scheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	record "k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	client "sigs.k8s.io/controller-runtime/pkg/client"
	restconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	// defaultRunInterval is used when a check does not specify a runInterval or it fails to parse.
	defaultRunInterval = time.Minute * 10
	// defaultRunTimeout is the amount of time a pod is allowed to run before it is considered timed out.
	defaultRunTimeout = 30 * time.Second
	// minimumScheduleInterval controls the shortest delay between scheduling scans when no check is due immediately.
	minimumScheduleInterval = time.Second
	// primaryCheckLabel is the canonical label key applied to checker pods so other components can find them quickly.
	primaryCheckLabel = "healthcheck"
	runUUIDLabel      = "kh-run-uuid"
	// timeoutGracePeriod adds a tiny buffer before flagging a run as failed so pods can finish cleanly at the
	// deadline without tripping a race.
	timeoutGracePeriod = 2 * time.Second
	// defaultMaxFailedPods is the maximum number of failed pods to retain for a check.
	defaultMaxFailedPods = 2
)

var (
	healthCheckGVR     = khapi.GroupVersion.WithResource("healthchecks")
	recorderSchemeOnce sync.Once
	recorderSchemeErr  error
)

// Kuberhealthy handles background processing for checks
type Kuberhealthy struct {
	Context     context.Context
	cancel      context.CancelFunc
	running     bool          // indicates that Start() has been called and this instance is running
	CheckClient client.Client // Kubernetes client for check CRUD
	restConfig  *rest.Config  // cached config for building informers once start() wires everything together

	Recorder record.EventRecorder // emits Kubernetes events for HealthCheck lifecycle transitions

	ReportingURL string

	MaxCompletedPodCount  int           // completed checker pods to retain per check
	MaxFailedPodCount     int           // failed checker pods to retain per check
	ErrorPodRetentionTime time.Duration // time to retain failed checker pods before pruning
	MaxCheckPodAge        time.Duration // age threshold for pruning stale checker pods

	DefaultRunInterval  time.Duration // run interval for checks that don't set spec.runInterval
	DefaultCheckTimeout time.Duration // timeout for checks that don't set spec.timeout

	leaderMu      sync.Mutex
	leaderContext context.Context
	leaderCancel  context.CancelFunc
	leaderRunning bool

	loopMu       sync.Mutex
	loopRunning  bool
	scheduleWake chan struct{} // signals the schedule loop to re-evaluate its next wake-up time
	doneChan     chan struct{} // signaled when shutdown completes

	metricsMu       sync.Mutex
	metricsSnapshot controllerMetricsSnapshot

	checkStartMu  sync.Mutex
	checkStarting map[types.NamespacedName]bool

	builtInMu   sync.Mutex
	builtInRuns map[types.NamespacedName]builtInRun
}

// New creates a new Kuberhealthy instance, event recorder, and optional shutdown notifier.
// The shutdown channel can be omitted or passed as nil if not needed.
func New(ctx context.Context, checkClient client.Client, doneChan ...chan struct{}) *Kuberhealthy {
	log.Infoln("New Kuberhealthy instance created")

	// build an event recorder when the environment supports it
	recorder := newEventRecorder()

	var ch chan struct{}
	if len(doneChan) > 0 {
		ch = doneChan[0]
	}

	return &Kuberhealthy{
		Context:               ctx,
		CheckClient:           checkClient,
		Recorder:              recorder,
		doneChan:              ch,
		MaxCompletedPodCount:  1,
		MaxFailedPodCount:     defaultMaxFailedPods,
		ErrorPodRetentionTime: 36 * time.Hour,
		MaxCheckPodAge:        0,
		DefaultRunInterval:    defaultRunInterval,
		DefaultCheckTimeout:   defaultRunTimeout,
		metricsSnapshot:       newControllerMetricsSnapshot(),
		checkStarting:         make(map[types.NamespacedName]bool),
		scheduleWake:          make(chan struct{}, 1),
	}
}

// wakeChan returns the channel used to wake the schedule loop, creating it when the
// instance was built without New.
func (kh *Kuberhealthy) wakeChan() chan struct{} {
	kh.loopMu.Lock()
	defer kh.loopMu.Unlock()
	if kh.scheduleWake == nil {
		kh.scheduleWake = make(chan struct{}, 1)
	}
	return kh.scheduleWake
}

// WakeScheduler asks the schedule loop to re-evaluate all HealthChecks right away instead of
// waiting for its current timer. It never blocks: if a wake-up is already pending it is a no-op.
func (kh *Kuberhealthy) WakeScheduler() {
	select {
	case kh.wakeChan() <- struct{}{}:
	default:
	}
}

// ConfigureReaper sets pod retention limits for the background reaper.
func (kh *Kuberhealthy) ConfigureReaper(maxCompletedPodCount int, maxFailedPodCount int, errorPodRetentionTime time.Duration, maxCheckPodAge time.Duration) {
	// Keep defaults when the caller supplies invalid values.
	if maxCompletedPodCount < 0 {
		return
	}
	if maxFailedPodCount < 0 {
		return
	}
	if errorPodRetentionTime < 0 {
		return
	}
	if maxCheckPodAge < 0 {
		return
	}

	// Store the configured limits for use during reaper sweeps.
	kh.MaxCompletedPodCount = maxCompletedPodCount
	kh.MaxFailedPodCount = maxFailedPodCount
	kh.ErrorPodRetentionTime = errorPodRetentionTime
	kh.MaxCheckPodAge = maxCheckPodAge
}

// newEventRecorder configures a Kubernetes event recorder for surfacing lifecycle events.
func newEventRecorder() record.EventRecorder {
	// load the controller configuration so we can talk to the API server
	cfg, err := restconfig.GetConfig()
	if err != nil {
		log.Errorln("event recorder disabled:", err)
		return nil
	}

	// create a clientset for emitting core/v1 events
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Errorln("event recorder disabled:", err)
		return nil
	}

	// broadcast events to the cluster so operators see lifecycle transitions
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: cs.CoreV1().Events("")})

	recorderSchemeOnce.Do(func() {
		recorderSchemeErr = khapi.AddToScheme(k8scheme.Scheme)
	})
	if recorderSchemeErr != nil {
		log.Errorln("event recorder disabled:", recorderSchemeErr)
		return nil
	}

	// create a recorder scoped to the kuberhealthy component name
	return broadcaster.NewRecorder(k8scheme.Scheme, corev1.EventSource{Component: "kuberhealthy"})
}

// SetCheckClient sets the controller's kube client for API operatons against the control plane. This must
// bet set before Start() is invoked, but can not be in the constructor because of an interdependency between
// the controller embedding the Kuberhealthy sturuct and the Kuberhealthy struct needing a client.Client.
// Using the same client.Client concurrently can cause rare memory access race conditions.
func (kh *Kuberhealthy) SetCheckClient(checkClient client.Client) {
	kh.CheckClient = checkClient
}

// SetReportingURL configures the endpoint check pods should report status to.
func (kh *Kuberhealthy) SetReportingURL(url string) {
	kh.ReportingURL = url
}

// SetCheckDefaults configures the run interval and timeout used for checks that don't set their own.
// Values that are zero or negative leave the current setting in place.
func (kh *Kuberhealthy) SetCheckDefaults(runInterval time.Duration, checkTimeout time.Duration) {
	// keep the current interval when the caller supplies an invalid one
	if runInterval > 0 {
		kh.DefaultRunInterval = runInterval
	}

	// keep the current timeout when the caller supplies an invalid one
	if checkTimeout > 0 {
		kh.DefaultCheckTimeout = checkTimeout
	}
}

// defaultInterval returns the run interval for checks without spec.runInterval, falling back to the
// built-in default when the instance was not configured.
func (kh *Kuberhealthy) defaultInterval() time.Duration {
	// instances built without New have no configured default
	if kh.DefaultRunInterval <= 0 {
		return defaultRunInterval
	}
	return kh.DefaultRunInterval
}

// defaultTimeout returns the timeout for checks without spec.timeout, falling back to the built-in
// default when the instance was not configured.
func (kh *Kuberhealthy) defaultTimeout() time.Duration {
	// instances built without New have no configured default
	if kh.DefaultCheckTimeout <= 0 {
		return defaultRunTimeout
	}
	return kh.DefaultCheckTimeout
}

// setLeaderContext records the current leader context and marks this instance as leader.
func (kh *Kuberhealthy) setLeaderContext(ctx context.Context, cancel context.CancelFunc) {
	kh.leaderMu.Lock()
	defer kh.leaderMu.Unlock()
	kh.leaderContext = ctx
	kh.leaderCancel = cancel
	kh.leaderRunning = true
}

// clearLeaderContext clears the leader context and returns the cancel function if present.
func (kh *Kuberhealthy) clearLeaderContext() context.CancelFunc {
	kh.leaderMu.Lock()
	defer kh.leaderMu.Unlock()
	cancel := kh.leaderCancel
	kh.leaderContext = nil
	kh.leaderCancel = nil
	kh.leaderRunning = false
	return cancel
}

// IsLeader reports whether this instance currently holds the leader lease.
func (kh *Kuberhealthy) IsLeader() bool {
	kh.leaderMu.Lock()
	defer kh.leaderMu.Unlock()
	return kh.leaderRunning
}

// controllerContext returns the context used for leader-only controller work.
func (kh *Kuberhealthy) controllerContext() context.Context {
	kh.leaderMu.Lock()
	leaderCtx := kh.leaderContext
	kh.leaderMu.Unlock()
	if leaderCtx != nil {
		return leaderCtx
	}
	return kh.Context
}

// Start begins background processing for HealthCheck resources.
// A Kubernetes rest.Config is optional; when provided, healthchecks will be
// watched for creation, update, and deletion events.
func (kh *Kuberhealthy) Start(ctx context.Context, cfg *rest.Config) error {
	err := kh.StartBase(ctx, cfg)
	if err != nil {
		return err
	}

	err = kh.StartLeaderTasks(ctx)
	if err != nil {
		return err
	}

	log.Infoln("Kuberhealthy start-up complete.")
	return nil
}

// StartBase initializes the controller runtime context without starting leader-only loops.
func (kh *Kuberhealthy) StartBase(ctx context.Context, cfg *rest.Config) error {
	if kh.IsStarted() {
		return fmt.Errorf("error: kuberhealthy main controller was started but it was already running")
	}

	if kh.CheckClient == nil {
		return fmt.Errorf("error: kuberhealthy main controller was started but it did not have a check client set. Use SetClient to set.")
	}

	kh.Context, kh.cancel = context.WithCancel(ctx)
	kh.running = true
	if kh.doneChan != nil {
		go func() {
			<-kh.Context.Done()
			kh.running = false
			kh.doneChan <- struct{}{}
		}()
	}
	kh.restConfig = cfg
	return nil
}

// StartLeaderTasks starts leader-only controllers, schedulers, and reapers.
func (kh *Kuberhealthy) StartLeaderTasks(ctx context.Context) error {
	if !kh.IsStarted() {
		return fmt.Errorf("error: kuberhealthy leader tasks requested before base start")
	}
	if ctx == nil {
		return fmt.Errorf("error: leader task context was nil")
	}
	if kh.IsLeader() {
		return nil
	}

	leaderCtx, leaderCancel := context.WithCancel(ctx)
	kh.setLeaderContext(leaderCtx, leaderCancel)

	go kh.startScheduleLoop(leaderCtx)
	go kh.runReaper(leaderCtx, time.Minute)

	resumeErr := kh.resumeCheckTimeouts(leaderCtx)
	if resumeErr != nil {
		log.Errorln("failed to resume running check timeouts:", resumeErr)
	}

	if kh.restConfig != nil {
		go kh.startKHCheckWatch(leaderCtx)
	}

	log.Infoln("Kuberhealthy leader tasks started.")
	return nil
}

// StopLeaderTasks stops leader-only loops without shutting down the web server.
func (kh *Kuberhealthy) StopLeaderTasks() {
	leaderCancel := kh.clearLeaderContext()
	if leaderCancel == nil {
		return
	}
	leaderCancel()
	log.Warnln("Kuberhealthy leader tasks stopped.")
}

// Stop halts background scheduling and marks the instance as no longer running.
func (kh *Kuberhealthy) Stop() {
	if !kh.IsStarted() {
		return
	}
	kh.StopLeaderTasks()
	if kh.cancel != nil {
		kh.cancel()
	}
	kh.running = false
}

// setLoopRunning sets the loopRunning flag in a threadsafe manner. When setting
// to true, it returns false if the loop was already running to prevent
// duplicates. When setting to false, it always returns true.
func (kh *Kuberhealthy) setLoopRunning(running bool) bool {
	kh.loopMu.Lock()
	defer kh.loopMu.Unlock()
	if running && kh.loopRunning {
		return false
	}
	kh.loopRunning = running
	return true
}

// startScheduleLoop periodically evaluates all known HealthChecks and starts new runs when due.
func (kh *Kuberhealthy) startScheduleLoop(ctx context.Context) {
	if !kh.setLoopRunning(true) {
		return
	}
	defer kh.setLoopRunning(false)

	delay := kh.scheduleChecks(ctx)
	if delay <= 0 {
		delay = minimumScheduleInterval
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	wake := kh.wakeChan()

	for {
		select {
		case <-ctx.Done():
			stopTimer(timer)
			return
		case <-timer.C:
			delay = kh.scheduleChecks(ctx)
			if delay <= 0 {
				delay = minimumScheduleInterval
			}
			timer.Reset(delay)
		case <-wake:
			// A HealthCheck was added, changed, or removed, so the delay computed
			// from the previous scan may be stale. Rescan and re-arm the timer.
			stopTimer(timer)
			delay = kh.scheduleChecks(ctx)
			if delay <= 0 {
				delay = minimumScheduleInterval
			}
			timer.Reset(delay)
		}
	}
}

// stopTimer stops a timer and drains its channel so it can be safely reset.
func stopTimer(timer *time.Timer) {
	if timer.Stop() {
		return
	}
	select {
	case <-timer.C:
	default:
	}
}

// scheduleChecks iterates through all HealthChecks, starts any that are due to run, and returns the shortest delay before the next evaluation should occur.
func (kh *Kuberhealthy) scheduleChecks(ctx context.Context) time.Duration {
	// Track the scheduler loop duration for metrics.
	startTime := time.Now()

	uList := &unstructured.UnstructuredList{}
	uList.SetGroupVersionKind(khapi.GroupVersion.WithKind("HealthCheckList"))
	err := kh.CheckClient.List(ctx, uList)
	if err != nil {
		log.Errorln("failed to list healthchecks:", err)
		// Record scheduler metrics even when listing fails.
		kh.recordSchedulerMetrics(time.Since(startTime), 0)
		return minimumScheduleInterval
	}

	nextDelay := time.Duration(0)
	started := false
	now := time.Now()
	dueChecks := 0
	for _, healthCheckItem := range uList.Items {
		// Calculate the effective run interval for the check.
		runInterval := kh.runIntervalForCheck(&healthCheckItem)

		var check khapi.HealthCheck
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(healthCheckItem.Object, &check)
		if err != nil {
			log.Errorf("failed to convert check %s/%s: %v", healthCheckItem.GetNamespace(), healthCheckItem.GetName(), err)
			continue
		}
		check.EnsureCreationTimestamp()

		if !check.Spec.IsBuiltIn() && check.CurrentUUID() != "" && check.Status.LastRunUnix == 0 {
			handled, err := kh.reconcilePendingPodRun(ctx, &check)
			if err != nil {
				log.Errorf("failed to reconcile pending run for %s/%s: %v", check.Namespace, check.Name, err)
			}
			if handled {
				nextDelay = minPositiveDuration(nextDelay, runInterval)
				continue
			}
		}

		if check.Spec.SingleRun && hasSingleRunExecuted(&check) {
			continue
		}

		lastStart := time.Unix(check.Status.LastRunUnix, 0)

		// determine when this check should run next
		remaining := runInterval - now.Sub(lastStart)
		if lastStart.IsZero() {
			remaining = 0
		}

		if check.CurrentUUID() != "" {
			nextDelay = minPositiveDuration(nextDelay, remaining)
			continue
		}

		if remaining > 0 {
			nextDelay = minPositiveDuration(nextDelay, remaining)
			continue
		}

		// Count checks that are due for scheduling.
		err = kh.startScheduledCheck(&check)
		if errors.Is(err, errSingleRunAlreadyExecuted) {
			continue
		}
		dueChecks++
		if err != nil {
			log.Errorf("failed to start check %s/%s: %v", check.Namespace, check.Name, err)
			continue
		}
		started = true
		if !check.Spec.SingleRun {
			nextDelay = minPositiveDuration(nextDelay, runInterval)
		}
	}

	// Record scheduler metrics after evaluating the checks.
	kh.recordSchedulerMetrics(time.Since(startTime), dueChecks)

	if started {
		return minimumScheduleInterval
	}
	if nextDelay <= 0 {
		return minimumScheduleInterval
	}
	if nextDelay < minimumScheduleInterval {
		return minimumScheduleInterval
	}
	return nextDelay
}

// minPositiveDuration returns the smallest positive duration, ignoring non-positive candidates.
func minPositiveDuration(current, candidate time.Duration) time.Duration {
	if candidate <= 0 {
		return current
	}
	if current <= 0 || candidate < current {
		return candidate
	}
	return current
}

// runIntervalForCheck returns the configured run interval for a check, falling back to the default.
func (kh *Kuberhealthy) runIntervalForCheck(u *unstructured.Unstructured) time.Duration {
	if v, found, err := unstructured.NestedString(u.Object, "spec", "runInterval"); err == nil && found && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		log.Errorf("invalid runInterval %q on check %s/%s", v, u.GetNamespace(), u.GetName())
	}
	return kh.defaultInterval()
}

// checkEventHandler wires HealthCheck watch events to controller handlers with a stable context.
type checkEventHandler struct {
	ctx context.Context
	kh  *Kuberhealthy
}

// handleAdd handles new HealthCheck resources.
func (h *checkEventHandler) handleAdd(obj interface{}) {
	khc, err := convertToKHCheck(obj)
	if err != nil {
		log.Errorln("error:", err)
		return
	}
	h.kh.handleCreate(h.ctx, khc)
	h.kh.WakeScheduler()
}

// handleUpdate handles HealthCheck updates.
func (h *checkEventHandler) handleUpdate(oldObj, newObj interface{}) {
	oldCheck, err := convertToKHCheck(oldObj)
	if err != nil {
		log.Errorln("error:", err)
		return
	}
	newCheck, err := convertToKHCheck(newObj)
	if err != nil {
		log.Errorln("error:", err)
		return
	}
	h.kh.handleUpdate(h.ctx, oldCheck, newCheck)
	if !apiequality.Semantic.DeepEqual(oldCheck.Spec, newCheck.Spec) {
		h.kh.WakeScheduler()
	}
}

// handleDelete handles HealthCheck deletions.
func (h *checkEventHandler) handleDelete(obj interface{}) {
	khc, err := convertToKHCheck(obj)
	if err != nil {
		log.Errorln("error:", err)
		return
	}
	h.kh.handleDelete(h.ctx, khc)
	h.kh.WakeScheduler()
}

// startKHCheckWatch begins watching HealthCheck resources and reacts to events.
func (kh *Kuberhealthy) startKHCheckWatch(ctx context.Context) {
	if kh.restConfig == nil {
		log.Errorln("kuberhealthy: start watch requested without a rest config")
		return
	}

	dyn, err := dynamic.NewForConfig(kh.restConfig)
	if err != nil {
		log.Errorln("kuberhealthy: failed to create dynamic client:", err)
		return
	}

	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, metav1.NamespaceAll, nil)
	inf := factory.ForResource(healthCheckGVR).Informer()

	handler := &checkEventHandler{
		ctx: ctx,
		kh:  kh,
	}
	inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    handler.handleAdd,
		UpdateFunc: handler.handleUpdate,
		DeleteFunc: handler.handleDelete,
	})

	go inf.Run(ctx.Done())
}

// errSingleRunAlreadyExecuted signals that a singleRunOnly check already ran and cannot start automatically again.
var errSingleRunAlreadyExecuted = errors.New("single-run check already executed")

// hasSingleRunExecuted reports whether a single-run HealthCheck has already started or completed a run.
// Pre-pod creation failures increment FailureCount while leaving LastRunUnix at 0, so they stay
// eligible for retry until a pod or built-in run actually starts.
func hasSingleRunExecuted(check *khapi.HealthCheck) bool {
	if check == nil {
		return false
	}
	return check.CurrentUUID() != "" ||
		check.Status.LastRunUnix != 0 ||
		check.Status.SuccessCount > 0 ||
		check.Status.LastOKUnix != 0
}

// handleCreate registers a finalizer on new checks and starts their initial run.
func (kh *Kuberhealthy) handleCreate(ctx context.Context, khc *khapi.HealthCheck) {
	err := kh.addFinalizer(ctx, khc)
	if err != nil {
		log.Errorln("error:", err)
		return
	}

	if khc.Spec.SingleRun && hasSingleRunExecuted(khc) {
		return
	}

	err = kh.startScheduledCheck(khc)
	if err != nil && !errors.Is(err, errSingleRunAlreadyExecuted) {
		log.Errorln("error:", err)
	}
}

// handleUpdate reconciles finalizers, restarts checks when their spec changes,
// and clears in-memory start flags when UUID is cleared (across instances).
func (kh *Kuberhealthy) handleUpdate(ctx context.Context, oldCheck *khapi.HealthCheck, newCheck *khapi.HealthCheck) {
	if !newCheck.GetDeletionTimestamp().IsZero() {
		if kh.hasFinalizer(newCheck) {
			err := kh.StopCheck(newCheck)
			if err != nil {
				log.Errorln("error:", err)
			}

			nn := types.NamespacedName{Namespace: newCheck.Namespace, Name: newCheck.Name}
			refreshed, err := khapi.GetCheck(ctx, kh.CheckClient, nn)
			if err != nil {
				log.Errorln("error:", err)
				return
			}

			err = kh.deleteFinalizer(ctx, refreshed)
			if err != nil {
				log.Errorln("error:", err)
			}
		}
		return
	}

	log.WithFields(log.Fields{
		"namespace": newCheck.Namespace,
		"name":      newCheck.Name,
	}).Info("modified checker pod")

	// If the UUID was cleared (either by this instance or another), release the in-memory start flag.
	// This ensures the check can be restarted on the next scheduler cycle, even if the pod report
	// was handled by a different instance (replica) and we're the leader.
	if oldCheck.CurrentUUID() != "" && newCheck.CurrentUUID() == "" {
		checkName := types.NamespacedName{
			Namespace: newCheck.Namespace,
			Name:      newCheck.Name,
		}
		log.WithFields(log.Fields{
			"namespace": newCheck.Namespace,
			"name":      newCheck.Name,
		}).Debug("releasing the in-memory start flag")
		kh.finishStartCheck(checkName)
	}

	err := kh.UpdateCheck(oldCheck, newCheck)
	if err != nil {
		log.Errorln("error:", err)
	}
}

// handleDelete removes finalizers and ensures pods are terminated when a check disappears.
func (kh *Kuberhealthy) handleDelete(ctx context.Context, khc *khapi.HealthCheck) {
	if kh.hasFinalizer(khc) {
		err := kh.StopCheck(khc)
		if err != nil {
			log.Errorln("error:", err)
		}

		nn := types.NamespacedName{Namespace: khc.Namespace, Name: khc.Name}
		refreshed, err := khapi.GetCheck(ctx, kh.CheckClient, nn)
		if err != nil {
			log.Errorln("error:", err)
			return
		}

		err = kh.deleteFinalizer(ctx, refreshed)
		if err != nil {
			log.Errorln("error:", err)
		}
		return
	}

	err := kh.StopCheck(khc)
	if err != nil {
		log.Errorln("error:", err)
	}
}

// resumeCheckTimeouts ensures active checks pick up timeout monitoring when Kuberhealthy restarts so that
// previously scheduled runs still fail at the correct time.
func (kh *Kuberhealthy) resumeCheckTimeouts(ctx context.Context) error {
	if kh.CheckClient == nil {
		return fmt.Errorf("check client not configured")
	}

	// pull every HealthCheck so we can resume timers for anything currently marked as running
	list := &khapi.HealthCheckList{}
	err := kh.CheckClient.List(ctx, list)
	if err != nil {
		return err
	}

	// iterate across the checks and restart a watcher for each active run
	for i := range list.Items {
		check := &list.Items[i]
		if check.CurrentUUID() == "" {
			// no pod is running for this check so there is nothing to resume
			continue
		}
		// restarting the watcher keeps pending timeouts accurate after controller restarts
		kh.startTimeoutWatcher(ctx, check)
	}

	return nil
}

// startTimeoutWatcher schedules a timeout evaluation for the provided check. The watcher runs in a separate
// goroutine so the caller does not block while waiting for the deadline.
func (kh *Kuberhealthy) startTimeoutWatcher(ctx context.Context, check *khapi.HealthCheck) {
	if check == nil {
		return
	}

	// only monitor checks that currently have a running pod
	uuid := check.CurrentUUID()
	if uuid == "" {
		return
	}

	// convert the stored start time to a Time value for deadline calculations
	startedAt := time.Unix(check.Status.LastRunUnix, 0)
	if startedAt.IsZero() {
		return
	}

	// respect the configured timeout for this check, falling back to the default when missing
	timeout := kh.checkTimeoutDuration(check)
	if timeout <= 0 {
		return
	}

	// capture identifiers we will need later inside the goroutine
	nn := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	// derive the deadline for the run along with the two second grace period before we flag a timeout
	deadline := startedAt.Add(timeout)
	failAt := deadline.Add(timeoutGracePeriod)

	// watch the run in the background and mark it failed if the deadline passes without a report
	go kh.awaitTimeout(ctx, nn, uuid, startedAt, timeout, failAt)
}

// awaitTimeout waits for the grace period to elapse and then evaluates whether the run needs to be failed.
func (kh *Kuberhealthy) awaitTimeout(ctx context.Context, checkName types.NamespacedName, uuid string, startedAt time.Time, timeout time.Duration, failAt time.Time) {
	// wait until the timeout (plus grace period) elapses or the controller shuts down
	wait := time.Until(failAt)
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()

		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
	}

	kh.failRunIfOverdue(checkName, uuid, startedAt, timeout)
}

// failRunIfOverdue refreshes the check and persists a timeout failure when the run still has the same UUID.
func (kh *Kuberhealthy) failRunIfOverdue(checkName types.NamespacedName, uuid string, startedAt time.Time, timeout time.Duration) {
	ctx := kh.controllerContext()

	// reload the check to ensure we are acting on fresh state from the API server
	check, err := kh.readCheck(checkName)
	if err != nil {
		log.Errorf("timeout: failed to read check %s/%s: %v", checkName.Namespace, checkName.Name, err)
		return
	}

	// stop if a newer run has already started or the current run finished successfully
	if check.CurrentUUID() != uuid {
		return
	}

	// ensure the configured timeout truly elapsed in case clocks moved while we were waiting
	if time.Since(startedAt) < timeout {
		return
	}

	// craft human-readable messages for both the status field and the emitted event
	messageID := uuid
	if messageID == "" {
		messageID = "unknown"
	}
	started := "unknown"
	if !startedAt.IsZero() {
		started = startedAt.UTC().Format(time.RFC3339)
	}
	statusMessage := fmt.Sprintf("check run %s timed out after %s (started at %s)", messageID, timeout, started)
	eventMessage := fmt.Sprintf("check run %s exceeded timeout %s", messageID, timeout)

	// short circuit if the check already reflects this timeout so we avoid duplicate events
	alreadyTimedOut := len(check.Status.Errors) == 1 && check.Status.Errors[0] == statusMessage && !check.Status.OK
	if alreadyTimedOut {
		return
	}

	// persist the timeout result on the check status so the web UI immediately reflects the failure
	check.SetCheckExecutionError([]string{statusMessage})
	check.SetNotOK()
	check.Status.FailureCount++
	check.Status.ConsecutiveFailures++
	check.Status.LastFailureUnix = time.Now().Unix()

	err = khapi.UpdateCheck(ctx, kh.CheckClient, check)
	if err != nil {
		log.Errorf("timeout: failed updating check %s/%s timeout status: %v", check.Namespace, check.Name, err)
		return
	}

	// emit a warning event to surface the timeout in kubectl describe and other tooling
	if kh.Recorder != nil {
		kh.Recorder.Event(check, corev1.EventTypeWarning, "CheckRunTimedOut", eventMessage)
	}

	// clear the UUID so the scheduler can enqueue the next run
	clearErr := kh.clearUUID(checkName)
	if clearErr != nil {
		log.Errorf("timeout: failed to clear uuid for %s/%s: %v", checkName.Namespace, checkName.Name, clearErr)
	}
}

// recordPodCreationFailure refreshes the check status, records the pod creation error, and marks the run as failed.
func (kh *Kuberhealthy) recordPodCreationFailure(checkName types.NamespacedName, err error) error {
	ctx := kh.controllerContext()

	// fetch the latest check to ensure we update the current status fields
	check, readErr := kh.readCheck(checkName)
	if readErr != nil {
		return readErr
	}

	// persist the creation failure on the status so operators immediately see the reason for the aborted run
	message := "check pod creation failed"
	if err != nil && err.Error() != "" {
		message = err.Error()
	}
	check.SetCheckExecutionError([]string{message})
	check.SetNotOK()
	check.Status.FailureCount++
	check.Status.ConsecutiveFailures++
	check.Status.LastFailureUnix = time.Now().Unix()

	// store the failure back to the API server
	return khapi.UpdateCheck(ctx, kh.CheckClient, check)
}

// checkTimeoutDuration returns the runtime limit for the provided check, defaulting when unset.
func (kh *Kuberhealthy) checkTimeoutDuration(check *khapi.HealthCheck) time.Duration {
	if check == nil {
		return 0
	}
	if check.Spec.Timeout != nil && check.Spec.Timeout.Duration > 0 {
		return check.Spec.Timeout.Duration
	}
	return kh.defaultTimeout()
}

// IsReportAllowed returns true when a checker pod is still permitted to report its result via the /check endpoint.
func (kh *Kuberhealthy) IsReportAllowed(check *khapi.HealthCheck, uuid string) bool {
	if check == nil {
		return true
	}
	if uuid == "" {
		return false
	}
	if check.CurrentUUID() != uuid {
		return false
	}

	timeout := kh.checkTimeoutDuration(check)
	if timeout <= 0 {
		return true
	}

	start := time.Unix(check.Status.LastRunUnix, 0)
	if start.IsZero() {
		return true
	}

	// block reports once the configured timeout has elapsed; the watcher will record the failure shortly after
	return time.Since(start) < timeout
}

// tryStartCheck marks a check as starting and rejects concurrent attempts.
func (kh *Kuberhealthy) tryStartCheck(checkName types.NamespacedName) bool {
	kh.checkStartMu.Lock()
	defer kh.checkStartMu.Unlock()

	if kh.checkStarting[checkName] {
		return false
	}

	kh.checkStarting[checkName] = true
	return true
}

// isCheckStarting reports whether a start attempt is currently in progress in this controller.
func (kh *Kuberhealthy) isCheckStarting(checkName types.NamespacedName) bool {
	kh.checkStartMu.Lock()
	defer kh.checkStartMu.Unlock()

	return kh.checkStarting[checkName]
}

// finishStartCheck clears the in-memory start guard for a check.
func (kh *Kuberhealthy) finishStartCheck(checkName types.NamespacedName) {
	kh.checkStartMu.Lock()
	defer kh.checkStartMu.Unlock()

	delete(kh.checkStarting, checkName)
}

// ReleaseCheckStart clears the in-memory start guard after a run completes.
func (kh *Kuberhealthy) ReleaseCheckStart(checkName types.NamespacedName) {
	kh.finishStartCheck(checkName)
}

// startScheduledCheck starts a check from automatic scheduling or watch events, ensuring
// persisted singleRunOnly history is checked when claiming the run UUID.
func (kh *Kuberhealthy) startScheduledCheck(healthCheck *khapi.HealthCheck) error {
	return kh.startCheck(healthCheck, true)
}

// StartCheck begins tracking and managing a HealthCheck whenever the controller observes a new resource.
func (kh *Kuberhealthy) StartCheck(healthCheck *khapi.HealthCheck) error {
	return kh.startCheck(healthCheck, false)
}

func (kh *Kuberhealthy) startCheck(healthCheck *khapi.HealthCheck, respectSingleRun bool) error {
	if !kh.IsLeader() {
		return fmt.Errorf("kuberhealthy instance is not leader")
	}
	if respectSingleRun && healthCheck.Spec.SingleRun && hasSingleRunExecuted(healthCheck) {
		return errSingleRunAlreadyExecuted
	}

	ctx := kh.controllerContext()

	// create a NamespacedName for additional calls
	checkName := types.NamespacedName{
		Namespace: healthCheck.GetNamespace(),
		Name:      healthCheck.GetName(),
	}

	if !kh.tryStartCheck(checkName) {
		return fmt.Errorf("check %s is already being started", checkName)
	}

	// use CurrentUUID to signal the check is running
	err := kh.claimCheckUUID(checkName, respectSingleRun)
	if err != nil {
		kh.finishStartCheck(checkName)
		if errors.Is(err, errSingleRunAlreadyExecuted) {
			return err
		}
		return fmt.Errorf("unable to set running UUID: %w", err)
	}
	log.Infoln("Starting healthcheck", healthCheck.GetNamespace(), healthCheck.GetName())

	// record the start time so we can persist it once the pod exists
	startTime := time.Now()
	healthCheck.Status.LastRunUnix = startTime.Unix()

	// HTTP and TCP checks run in the controller instead of a checker pod
	if healthCheck.Spec.IsBuiltIn() {
		return kh.startBuiltInCheck(ctx, checkName, startTime)
	}

	// craft a full pod spec using the check's pod spec
	podSpec := kh.CheckPodSpec(healthCheck)

	// create the checker pod and unwind the run metadata only when the pod definitely was not created
	err = kh.CheckClient.Create(ctx, podSpec)
	if err != nil {
		runUUID := podSpec.Labels[runUUIDLabel]
		pod, found, lookupErr := kh.findRunPod(ctx, healthCheck.Namespace, podSpec.Name, runUUID)
		if lookupErr == nil && found {
			podSpec = pod
		} else if lookupErr != nil || isUncertainPodCreateError(err) {
			kh.finishStartCheck(checkName)
			return fmt.Errorf("failed to create check pod (outcome uncertain, preserving UUID claim): %w", err)
		} else {
			if kh.Recorder != nil {
				kh.Recorder.Event(healthCheck, corev1.EventTypeWarning, "PodCreateFailed", fmt.Sprintf("failed to create pod: %v", err))
			}
			creationErr := fmt.Errorf("failed to create check pod: %w", err)
			statusErr := kh.recordPodCreationFailure(checkName, creationErr)
			if statusErr != nil {
				log.Errorf("start check: failed to persist pod creation failure for %s/%s: %v", healthCheck.Namespace, healthCheck.Name, statusErr)
			}
			clearErr := kh.clearUUID(checkName)
			if clearErr != nil {
				log.Errorf("start check: failed to clear uuid for %s/%s after pod creation error: %v", healthCheck.Namespace, healthCheck.Name, clearErr)
			}
			return creationErr
		}
	}

	// persist the start time now that the pod exists so timeout tracking resumes accurately
	err = kh.setLastRunTime(checkName, startTime)
	if err != nil {
		kh.finishStartCheck(checkName)
		return fmt.Errorf("unable to set check start time: %w", err)
	}
	if kh.Recorder != nil {
		kh.Recorder.Eventf(healthCheck, corev1.EventTypeNormal, "PodStarted", "check pod scheduled at %s", startTime.Format(time.RFC3339))
	}
	log.WithFields(log.Fields{
		"namespace": healthCheck.Namespace,
		"name":      healthCheck.Name,
		"pod":       podSpec.Name,
	}).Info("Created checker pod")
	if kh.Recorder != nil {
		kh.Recorder.Eventf(healthCheck, corev1.EventTypeNormal, "PodCreated", "created pod %s", podSpec.Name)
	}

	freshCheck, err := kh.readCheck(checkName)
	if err != nil {
		kh.finishStartCheck(checkName)
		return fmt.Errorf("failed to refresh check %s after start: %w", checkName.String(), err)
	}
	kh.startTimeoutWatcher(ctx, freshCheck)
	return nil
}

func isUncertainPodCreateError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var statusErr apierrors.APIStatus
	if errors.As(err, &statusErr) {
		return statusErr.Status().Code >= 500
	}
	return false
}

func (kh *Kuberhealthy) findRunPod(ctx context.Context, namespace, podName, runUUID string) (*corev1.Pod, bool, error) {
	if podName != "" {
		pod := &corev1.Pod{}
		err := kh.CheckClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, pod)
		if err == nil {
			return pod, true, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, false, err
		}
	}
	if runUUID == "" {
		return nil, false, nil
	}
	pods := &corev1.PodList{}
	if err := kh.CheckClient.List(ctx, pods,
		client.InNamespace(namespace),
		client.MatchingLabels{runUUIDLabel: runUUID},
	); err != nil {
		return nil, false, err
	}
	if len(pods.Items) == 0 {
		return nil, false, nil
	}
	return &pods.Items[0], true, nil
}

func (kh *Kuberhealthy) reconcilePendingPodRun(ctx context.Context, check *khapi.HealthCheck) (bool, error) {
	checkName := types.NamespacedName{Namespace: check.Namespace, Name: check.Name}
	if kh.isCheckStarting(checkName) {
		return true, nil
	}
	pod, found, err := kh.findRunPod(ctx, check.Namespace, "", check.CurrentUUID())
	if err != nil {
		return true, err
	}
	if found {
		startedAt := pod.CreationTimestamp.Time
		if startedAt.IsZero() {
			startedAt = time.Now()
		}
		if err := kh.setLastRunTime(checkName, startedAt); err != nil {
			return true, err
		}
		check.Status.LastRunUnix = startedAt.Unix()
		freshCheck, err := kh.readCheck(checkName)
		if err != nil {
			return true, err
		}
		kh.startTimeoutWatcher(ctx, freshCheck)
		return true, nil
	}
	if err := kh.clearUUID(checkName); err != nil {
		return true, err
	}
	check.SetCurrentUUID("")
	return false, nil
}

// CheckPodSpec builds a pod for this check's run.
func (kh *Kuberhealthy) CheckPodSpec(healthCheck *khapi.HealthCheck) *corev1.Pod {

	// generate a random suffix and concatenate a unique pod name
	suffix := uuid.NewString()
	if len(suffix) > 5 {
		suffix = suffix[:5]
	}
	podName := fmt.Sprintf("%s-%s", healthCheck.GetName(), suffix)

	checkName := types.NamespacedName{Namespace: healthCheck.Namespace, Name: healthCheck.Name}
	uuid, err := kh.getCurrentUUID(checkName)
	if err != nil {
		log.Errorf("failed to get check uuid: %v", err)
	}

	// formulate a full pod spec
	podSpec := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   healthCheck.GetNamespace(),
			Annotations: map[string]string{},
			Labels:      map[string]string{},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(healthCheck, khapi.GroupVersion.WithKind("HealthCheck")),
			},
		},
		Spec: healthCheck.Spec.PodSpec.Spec,
	}

	if md := healthCheck.Spec.PodSpec.Metadata; md != nil {
		for k, v := range md.Annotations {
			podSpec.Annotations[k] = v
		}
		for k, v := range md.Labels {
			podSpec.Labels[k] = v
		}
	}
	for k, v := range healthCheck.Spec.ExtraAnnotations {
		podSpec.Annotations[k] = v
	}
	for k, v := range healthCheck.Spec.ExtraLabels {
		podSpec.Labels[k] = v
	}

	// add required annotations
	podSpec.Annotations["createdBy"] = "kuberhealthy"
	podSpec.Annotations[runUUIDLabel] = uuid
	// reference the check's last run time instead of the pod spec's creation timestamp
	podSpec.Annotations["createdTime"] = time.Unix(healthCheck.Status.LastRunUnix, 0).String()
	podSpec.Annotations["kuberhealthyCheckName"] = healthCheck.Name

	// add required labels
	podSpec.Labels[primaryCheckLabel] = healthCheck.Name
	podSpec.Labels[runUUIDLabel] = uuid

	// Inject controller-managed metadata needed by checker pods.
	envVars := []corev1.EnvVar{
		{Name: envs.KHReportingURL, Value: kh.ReportingURL},
		{Name: envs.KHRunUUID, Value: uuid},
		{
			Name: envs.KHPodNamespace,
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
	}
	// Inject a run deadline so checks can self-timeout before the controller does.
	deadline, hasDeadline := kh.checkRunDeadlineUnix(healthCheck)
	if hasDeadline {
		envVars = append(envVars, corev1.EnvVar{Name: envs.KHDeadline, Value: deadline})
	}
	for i := range podSpec.Spec.Containers {
		c := &podSpec.Spec.Containers[i]
		for _, v := range envVars {
			c.Env = setEnvVar(c.Env, v)
		}
	}
	for i := range podSpec.Spec.InitContainers {
		c := &podSpec.Spec.InitContainers[i]
		for _, v := range envVars {
			c.Env = setEnvVar(c.Env, v)
		}
	}

	return podSpec
}

// checkRunDeadlineUnix returns the run deadline as a unix timestamp string when available.
func (kh *Kuberhealthy) checkRunDeadlineUnix(check *khapi.HealthCheck) (string, bool) {
	if check == nil {
		return "", false
	}

	startedAt := time.Unix(check.Status.LastRunUnix, 0)
	if startedAt.IsZero() {
		return "", false
	}

	timeout := kh.checkTimeoutDuration(check)
	if timeout <= 0 {
		return "", false
	}

	deadline := startedAt.Add(timeout).Unix()
	return strconv.FormatInt(deadline, 10), true
}

// setEnvVar ensures the provided environment variable is present, replacing existing entries.
func setEnvVar(vars []corev1.EnvVar, v corev1.EnvVar) []corev1.EnvVar {
	for i := range vars {
		if vars[i].Name == v.Name {
			vars[i] = v
			return vars
		}
	}
	return append(vars, v)
}

// StopCheck stops tracking and managing a HealthCheck when the resource is removed.
func (kh *Kuberhealthy) StopCheck(healthCheck *khapi.HealthCheck) error {
	log.Infoln("Stopping healthcheck", healthCheck.GetNamespace(), healthCheck.GetName())
	ctx := kh.controllerContext()

	// clear CurrentUUID to indicate the check is no longer running
	oldUUID := healthCheck.CurrentUUID()
	checkName := createNamespacedName(healthCheck.GetName(), healthCheck.GetNamespace())
	// Serialize cancellation and guard release with probe registration and completion.
	kh.builtInMu.Lock()
	kh.cancelBuiltInCheckLocked(checkName, oldUUID)
	kh.clearUUID(checkName)
	kh.builtInMu.Unlock()

	// calculate the run time and record it
	lastRunTime, err := kh.getLastRunTime(checkName)
	if err != nil {
		return err
	}

	// calculate the last run duration and store it
	runTime := time.Since(lastRunTime)
	err = kh.setRunDuration(checkName, runTime)
	if err != nil {
		return err
	}

	if oldUUID == "" {
		return nil
	}

	var podList corev1.PodList
	err = kh.CheckClient.List(ctx, &podList,
		client.InNamespace(healthCheck.GetNamespace()),
		client.MatchingLabels(map[string]string{runUUIDLabel: oldUUID}),
	)
	if err != nil {
		return fmt.Errorf("failed to list check pods: %w", err)
	}
	for i := range podList.Items {
		podRef := &podList.Items[i]
		deleteErr := kh.CheckClient.Delete(ctx, podRef)
		if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
			return fmt.Errorf("failed to delete checker pod %s: %w", podRef.Name, deleteErr)
		}
		log.WithFields(log.Fields{
			"namespace": healthCheck.Namespace,
			"name":      healthCheck.Name,
			"pod":       podRef.Name,
		}).Info("Deleted checker pod")
	}
	return nil
}

// UpdateCheck handles the event of a check getting updated in place
func (kh *Kuberhealthy) UpdateCheck(oldKHCheck *khapi.HealthCheck, newKHCheck *khapi.HealthCheck) error {
	log.WithFields(log.Fields{
		"namespace": newKHCheck.Namespace,
		"name":      newKHCheck.Name,
		"pod":       newKHCheck.Name,
	}).Info("KHCheck resource updated")
	// TODO - do we do anything on updates to reload the latest check? How do we prevent locking into an infinite update window with the controller?

	// // stop the check
	// err := kh.StopCheck(oldKHCheck)
	// if err != nil {
	// 	return fmt.Errorf("failed to stop check for updating: %w", err)
	// }

	// // start the check again
	// err = kh.StartCheck(newKHCheck)
	// if err != nil {
	// 	return fmt.Errorf("failed to start check after updating: %w", err)
	// }
	return nil
}

// IsStarted returns if this instance is running or not
func (kh *Kuberhealthy) IsStarted() bool {
	return kh.running
}

// runReaper periodically scans all HealthCheck pods and cleans up any that have exceeded their configured runtime or lingered after completion.
func (kh *Kuberhealthy) runReaper(ctx context.Context, interval time.Duration) {
	// tick on the requested cadence so we sweep for pods that can be removed from the cluster
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// controller is shutting down so there is no more cleanup to perform
			return
		case <-ticker.C:
			// sweep once per tick and log failures so operators can diagnose cleanups that stall
			err := kh.reapOnce()
			if err != nil {
				log.Errorln("reaper:", err)
			}
		}
	}
}

// reapOnce performs a single scan of HealthChecks and applies cleanup logic. It is primarily exposed for unit testing.
func (kh *Kuberhealthy) reapOnce() error {
	// Track the duration of each reaper sweep for metrics.
	startTime := time.Now()

	ctx := kh.controllerContext()

	// gather every HealthCheck so we can inspect their pod history
	var checkList khapi.HealthCheckList
	err := kh.CheckClient.List(ctx, &checkList)
	if err != nil {
		// Record sweep duration even when listing fails.
		kh.recordReaperMetrics(time.Since(startTime))
		return err
	}
	for i := range checkList.Items {
		// EnsureCreationTimestamp backfills metadata for fake clients in unit tests
		checkList.Items[i].EnsureCreationTimestamp()
	}

	for i := range checkList.Items {
		check := &checkList.Items[i]
		cleanupErr := kh.cleanupPodsForCheck(check)
		if cleanupErr != nil {
			log.Errorf("reaper: cleanup pods for %s/%s: %v", check.Namespace, check.Name, cleanupErr)
		}
	}

	// Record the sweep duration for metrics after cleanup completes.
	kh.recordReaperMetrics(time.Since(startTime))

	return nil
}

// cleanupPodsForCheck evaluates every pod owned by the provided check and deletes any that violate lifecycle policies.
func (kh *Kuberhealthy) cleanupPodsForCheck(check *khapi.HealthCheck) error {
	ctx := kh.controllerContext()

	// start from the default timeout so deadline math has a baseline
	timeout := kh.defaultTimeout()

	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(check)
	if err == nil {
		spec, ok := raw["spec"].(map[string]interface{})
		if ok {
			if v, found := spec["timeout"].(string); found {
				d, parseErr := time.ParseDuration(v)
				if parseErr == nil {
					timeout = d
				}
			}
		}
	}

	var podList corev1.PodList
	err = kh.CheckClient.List(ctx, &podList,
		client.InNamespace(check.Namespace),
		client.HasLabels{runUUIDLabel},
	)
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}

	// Capture the time once so we have consistent age calculations for the sweep.
	now := time.Now()

	// Track completed and failed pods for count-based pruning.
	var completedPods []corev1.Pod
	var failedPods []corev1.Pod

	for pod := range podList.Items {
		podRef := &podList.Items[pod]
		labelMatch := podRef.Labels[primaryCheckLabel] == check.Name
		if !labelMatch {
			// a stale pod from another check slipped through the label selector
			continue
		}

		// Evaluate age-based cleanup against the pod creation timestamp.
		podAge := now.Sub(podRef.CreationTimestamp.Time)
		if kh.MaxCheckPodAge > 0 && podAge > kh.MaxCheckPodAge {
			msg := fmt.Sprintf("deleted pod %s after exceeding max age %s", podRef.Name, kh.MaxCheckPodAge)
			err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckPodExpired", msg)
			if err != nil {
				log.Errorf("reaper: failed deleting expired pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
			}
			continue
		}

		switch podRef.Status.Phase {
		case corev1.PodRunning, corev1.PodPending, corev1.PodUnknown:
			// For running pods, allow twice the timeout with a five minute minimum.
			maxAge := timeout * 2
			if maxAge < 5*time.Minute {
				maxAge = 5 * time.Minute
			}
			if podAge <= maxAge {
				continue
			}
			msg := fmt.Sprintf("deleted pod %s after exceeding timeout %s", podRef.Name, timeout)
			err := kh.deletePod(check, podRef, corev1.EventTypeWarning, "CheckRunTimeout", msg)
			if err != nil {
				log.Errorf("reaper: failed deleting timed out pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
			}
		case corev1.PodSucceeded:
			// Delete immediately when the completed retention count is zero.
			if kh.MaxCompletedPodCount == 0 {
				msg := fmt.Sprintf("deleted completed pod %s after %s", podRef.Name, podAge)
				err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckPodReaped", msg)
				if err != nil {
					log.Errorf("reaper: failed deleting completed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
				}
				continue
			}
			completedPods = append(completedPods, *podRef)
		case corev1.PodFailed:
			// Delete immediately when the failed retention count is zero.
			if kh.MaxFailedPodCount == 0 {
				msg := fmt.Sprintf("deleted failed pod %s after %s", podRef.Name, podAge)
				err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckFailedPodReaped", msg)
				if err != nil {
					log.Errorf("reaper: failed deleting failed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
				}
				continue
			}
			failedPods = append(failedPods, *podRef)
		default:
			// Treat unexpected phases as failures so they are still trimmed.
			log.Errorf("reaper: encountered pod %s/%s with unexpected phase %s", podRef.Namespace, podRef.Name, podRef.Status.Phase)
			if kh.MaxFailedPodCount == 0 {
				msg := fmt.Sprintf("deleted failed pod %s after %s", podRef.Name, podAge)
				err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckFailedPodReaped", msg)
				if err != nil {
					log.Errorf("reaper: failed deleting failed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
				}
				continue
			}
			failedPods = append(failedPods, *podRef)
		}
	}

	// Trim completed pods once we have the full list for the check.
	kh.reapCompletedPodsByCount(check, completedPods, kh.MaxCompletedPodCount)

	// Drop failed pods that exceed the retention window before applying count-based pruning.
	failedPods = kh.reapFailedPodsByAge(check, failedPods, kh.ErrorPodRetentionTime)

	// Trim failed pods once the retention window is enforced.
	kh.reapFailedPodsByCount(check, failedPods, kh.MaxFailedPodCount)

	return nil
}

// reapCompletedPodsByCount deletes completed pods beyond the configured retention count.
func (kh *Kuberhealthy) reapCompletedPodsByCount(check *khapi.HealthCheck, pods []corev1.Pod, maxCount int) {
	// Skip trimming when retention is disabled or already within limits.
	if maxCount <= 0 {
		return
	}
	if len(pods) <= maxCount {
		return
	}

	// Sort newest first so we can delete from the tail.
	sort.Slice(pods, func(i, j int) bool {
		iTime := pods[i].CreationTimestamp.Time
		jTime := pods[j].CreationTimestamp.Time
		if !iTime.Equal(jTime) {
			return iTime.After(jTime)
		}
		return pods[i].Name > pods[j].Name
	})

	// Delete pods beyond the retention threshold.
	for pod := maxCount; pod < len(pods); pod++ {
		podRef := &pods[pod]
		msg := fmt.Sprintf("removed completed pod %s while trimming backlog", podRef.Name)
		err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckPodReaped", msg)
		if err != nil {
			log.Errorf("reaper: failed deleting completed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
		}
	}
}

// reapFailedPodsByAge deletes failed pods older than the retention window and returns the remaining pods.
func (kh *Kuberhealthy) reapFailedPodsByAge(check *khapi.HealthCheck, pods []corev1.Pod, retentionTime time.Duration) []corev1.Pod {
	// Skip age-based trimming when no retention window is configured.
	if retentionTime <= 0 {
		return pods
	}

	// Convert the retention duration into an age threshold for pod cleanup.
	retentionWindow := retentionTime
	now := time.Now()
	var retained []corev1.Pod

	for i := range pods {
		podRef := &pods[i]
		podAge := now.Sub(podRef.CreationTimestamp.Time)
		if podAge <= retentionWindow {
			retained = append(retained, *podRef)
			continue
		}

		msg := fmt.Sprintf("removed failed pod %s after %s", podRef.Name, podAge)
		err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckFailedPodReaped", msg)
		if err != nil {
			log.Errorf("reaper: failed deleting expired failed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
		}
	}

	return retained
}

// reapFailedPodsByCount deletes failed pods beyond the configured retention count.
func (kh *Kuberhealthy) reapFailedPodsByCount(check *khapi.HealthCheck, pods []corev1.Pod, maxCount int) {
	// Skip trimming when retention is disabled or already within limits.
	if maxCount <= 0 {
		return
	}
	if len(pods) <= maxCount {
		return
	}

	// Sort newest first so we can delete from the tail.
	sort.Slice(pods, func(i, j int) bool {
		iTime := pods[i].CreationTimestamp.Time
		jTime := pods[j].CreationTimestamp.Time
		if !iTime.Equal(jTime) {
			return iTime.After(jTime)
		}
		return pods[i].Name > pods[j].Name
	})

	// Delete pods beyond the retention threshold.
	for pod := maxCount; pod < len(pods); pod++ {
		podRef := &pods[pod]
		msg := fmt.Sprintf("removed failed pod %s while trimming backlog", podRef.Name)
		err := kh.deletePod(check, podRef, corev1.EventTypeNormal, "CheckFailedPodReaped", msg)
		if err != nil {
			log.Errorf("reaper: failed deleting failed pod %s/%s: %v", podRef.Namespace, podRef.Name, err)
		}
	}
}

// deletePod removes the given pod and emits the standard log and Kubernetes event entries.
func (kh *Kuberhealthy) deletePod(check *khapi.HealthCheck, pod *corev1.Pod, eventType, reason, message string) error {
	ctx := kh.controllerContext()
	err := kh.CheckClient.Delete(ctx, pod)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}

	log.WithFields(log.Fields{
		"namespace": check.Namespace,
		"name":      check.Name,
		"pod":       pod.Name,
	}).Info("deleted checker pod")

	// Track reaper deletions by reason for metrics.
	metricReason := reaperReasonFromEvent(reason)
	if metricReason != "" {
		kh.incrementReaperDelete(metricReason)
	}

	if kh.Recorder != nil {
		kh.Recorder.Event(check, eventType, reason, message)
	}

	return nil
}

// reaperReasonFromEvent maps event reasons to metrics labels.
func reaperReasonFromEvent(reason string) string {
	if reason == "CheckRunTimeout" {
		return "timeout"
	}
	if reason == "CheckPodReaped" {
		return "completed"
	}
	if reason == "CheckFailedPodReaped" {
		return "failed"
	}
	if reason == "CheckPodExpired" {
		return "expired"
	}
	return ""
}

// readCheck fetches a check from the cluster.
func (k *Kuberhealthy) readCheck(checkName types.NamespacedName) (*khapi.HealthCheck, error) {
	ctx := k.controllerContext()
	return khapi.GetCheck(ctx, k.CheckClient, checkName)
}

// setCheckExecutionError sets an execution error for a HealthCheck in its CRD status
func (k *Kuberhealthy) setCheckExecutionError(checkName types.NamespacedName, checkErrors []string) error {
	ctx := k.controllerContext()

	// get the check as it is right now
	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	// set the errors
	khCheck.Status.Errors = checkErrors
	if len(checkErrors) > 0 {
		khCheck.Status.ConsecutiveFailures++
		khCheck.Status.FailureCount++
		khCheck.Status.LastFailureUnix = time.Now().Unix()
	}

	// update the HealthCheck resource
	err = k.CheckClient.Status().Update(ctx, khCheck)
	if err != nil {
		return fmt.Errorf("failed to update check errors with error: %w", err)
	}
	return nil
}

// // setUUID sets the specified UUID on the check
// func (k *Kuberhealthy) setUUID(checkName types.NamespacedName, uuid string) error {

// 	// get the check as it is right now
// 	khCheck, err := k.getCheck(checkName)
// 	if err != nil {
// 		return fmt.Errorf("failed to get check: %w", err)
// 	}

// 	// set the errors
// 	khCheck.Status.CurrentUUID = uuid

// 	// update the HealthCheck resource
// 	err = k.CheckClient.Status().Update(k.Context, khCheck)
// 	if err != nil {
// 		return fmt.Errorf("failed to update check uuid with error: %w", err)
// 	}
// 	return nil
// }

// clearUUID clears the UUID assigned to the check, which indicates
// that it is not running.
func (k *Kuberhealthy) clearUUID(checkName types.NamespacedName) error {
	defer k.finishStartCheck(checkName)

	ctx := k.controllerContext()

	// get the check as it is right now
	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	// set the errors
	khCheck.SetCurrentUUID("")

	// update the HealthCheck resource
	err = khapi.UpdateCheck(ctx, k.CheckClient, khCheck)
	if err != nil {
		return fmt.Errorf("failed to update check with fresh uuid with error: %w", err)
	}
	return nil
}

// setFreshUUID generates a UUID and sets it on the check.
func (k *Kuberhealthy) setFreshUUID(checkName types.NamespacedName) error {
	return k.claimCheckUUID(checkName, false)
}

// claimCheckUUID generates a UUID and sets it on the check, aborting automatic starts
// for singleRunOnly checks whose persisted status shows a run has already happened.
func (k *Kuberhealthy) claimCheckUUID(checkName types.NamespacedName, respectSingleRun bool) error {
	ctx := k.controllerContext()

	// retry on conflict so a concurrent update to the check does not make
	// the start fail until the next scheduled run
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// get the check as it is right now
		khCheck, err := k.readCheck(checkName)
		if err != nil {
			return fmt.Errorf("failed to get check: %w", err)
		}
		if respectSingleRun && khCheck.Spec.SingleRun && hasSingleRunExecuted(khCheck) {
			return errSingleRunAlreadyExecuted
		}

		khCheck.SetCurrentUUID(uuid.NewString())

		// update the HealthCheck resource
		err = khapi.UpdateCheck(ctx, k.CheckClient, khCheck)
		if err != nil {
			return fmt.Errorf("failed to update check with fresh uuid with error: %w", err)
		}
		return nil
	})
}

// setOK sets the OK property on the status of a HealthCheck
func (k *Kuberhealthy) setOK(checkName types.NamespacedName, ok bool) error {
	ctx := k.controllerContext()

	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	khCheck.Status.OK = ok
	if ok {
		khCheck.Status.ConsecutiveFailures = 0
		khCheck.Status.SuccessCount++
		khCheck.Status.LastOKUnix = time.Now().Unix()
	}

	err = k.CheckClient.Status().Update(ctx, khCheck)
	if err != nil {
		return fmt.Errorf("failed to update OK status: %w", err)
	}

	return nil
}

// getLastRunTime gets the last run start time unix time
func (k *Kuberhealthy) getLastRunTime(checkName types.NamespacedName) (time.Time, error) {
	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to get check: %w", err)
	}

	// secs is your Unix timestamp in seconds (int64)
	t := time.Unix(khCheck.Status.LastRunUnix, 0).UTC()
	return t, nil
}

// setLastRunTime sets the last run start time unix time
func (k *Kuberhealthy) setLastRunTime(checkName types.NamespacedName, lastRunTime time.Time) error {
	ctx := k.controllerContext()

	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	khCheck.Status.LastRunUnix = lastRunTime.Unix()

	err = khapi.UpdateCheck(ctx, k.CheckClient, khCheck)
	if err != nil {
		return fmt.Errorf("failed to update LastRun time: %w", err)
	}

	return nil
}

// setRunDuration sets the time the last check took to run
func (k *Kuberhealthy) setRunDuration(checkName types.NamespacedName, runDuration time.Duration) error {
	ctx := k.controllerContext()

	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return fmt.Errorf("failed to get check: %w", err)
	}

	khCheck.Status.LastRunDuration = runDuration

	err = khapi.UpdateCheck(ctx, k.CheckClient, khCheck)
	if err != nil {
		return fmt.Errorf("failed to update RunDuration: %w", err)
	}

	return nil
}

// isCheckRunning returns true if the check's CurrentUUID is set because we assume
// checks only have a CurrentUUID when they are running.
func (k *Kuberhealthy) isCheckRunning(checkName types.NamespacedName) (bool, error) {
	uuid, err := k.getCurrentUUID(checkName)
	if err != nil {
		return false, err
	}
	return uuid != "", nil
}

// getCurrentUUID returns the CurrentUUID string for the specified check.
func (k *Kuberhealthy) getCurrentUUID(checkName types.NamespacedName) (string, error) {
	khCheck, err := k.readCheck(checkName)
	if err != nil {
		return "", fmt.Errorf("failed to get check: %w", err)
	}

	return khCheck.CurrentUUID(), nil
}
