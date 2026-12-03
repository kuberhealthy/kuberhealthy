package kuberhealthy

import (
	"sort"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
)

// controllerMetricsSnapshot stores controller-level metrics for Prometheus export.
type controllerMetricsSnapshot struct {
	SchedulerLoopDurationSeconds   float64
	SchedulerDueChecks             int
	ReaperLastSweepDurationSeconds float64
	ReaperDeletedPodsTotalByReason map[string]int64
	CheckExecutionDurations        map[string]*health.DurationHistogram
}

// newControllerMetricsSnapshot creates a snapshot with initialized maps.
func newControllerMetricsSnapshot() controllerMetricsSnapshot {
	return controllerMetricsSnapshot{
		ReaperDeletedPodsTotalByReason: map[string]int64{},
		CheckExecutionDurations:        map[string]*health.DurationHistogram{},
	}
}

// recordSchedulerMetrics stores the latest scheduler loop metrics.
func (kh *Kuberhealthy) recordSchedulerMetrics(duration time.Duration, dueChecks int) {
	// Guard against nil receiver usage.
	if kh == nil {
		return
	}

	// Normalize negative durations.
	if duration < 0 {
		duration = 0
	}

	// Store the scheduler loop metrics under lock.
	kh.metricsMu.Lock()
	kh.metricsSnapshot.SchedulerLoopDurationSeconds = duration.Seconds()
	kh.metricsSnapshot.SchedulerDueChecks = dueChecks
	kh.metricsMu.Unlock()
}

// recordReaperMetrics stores the latest reaper sweep duration.
func (kh *Kuberhealthy) recordReaperMetrics(duration time.Duration) {
	// Guard against nil receiver usage.
	if kh == nil {
		return
	}

	// Normalize negative durations.
	if duration < 0 {
		duration = 0
	}

	// Store the reaper sweep duration under lock.
	kh.metricsMu.Lock()
	kh.metricsSnapshot.ReaperLastSweepDurationSeconds = duration.Seconds()
	kh.metricsMu.Unlock()
}

// incrementReaperDelete records a deletion event for the provided reason.
func (kh *Kuberhealthy) incrementReaperDelete(reason string) {
	// Guard against nil receiver usage.
	if kh == nil {
		return
	}

	// Ignore empty reasons to keep metrics clean.
	if reason == "" {
		return
	}

	// Update the running totals under lock.
	kh.metricsMu.Lock()
	kh.metricsSnapshot.ReaperDeletedPodsTotalByReason[reason]++
	kh.metricsMu.Unlock()
}

// RecordCheckExecutionDuration records one completed check run duration into the
// cumulative per-check Prometheus histogram.
func (kh *Kuberhealthy) RecordCheckExecutionDuration(namespace string, check string, duration time.Duration) {
	// Guard against nil receiver usage.
	if kh == nil {
		return
	}

	// Ignore empty check names to avoid malformed metric series.
	if check == "" {
		return
	}

	// Clamp negative durations caused by clock skew across nodes or replicas.
	if duration < 0 {
		duration = 0
	}

	durationSeconds := duration.Seconds()
	key := namespace + "/" + check

	// Update cumulative bucket counts, sum, and total count under lock.
	kh.metricsMu.Lock()
	if kh.metricsSnapshot.CheckExecutionDurations == nil {
		kh.metricsSnapshot.CheckExecutionDurations = map[string]*health.DurationHistogram{}
	}
	hist, exists := kh.metricsSnapshot.CheckExecutionDurations[key]
	if !exists {
		hist = &health.DurationHistogram{
			Namespace:    namespace,
			Check:        check,
			BucketCounts: make([]uint64, len(health.CheckExecutionDurationBuckets)),
		}
		kh.metricsSnapshot.CheckExecutionDurations[key] = hist
	}
	for i, upperBound := range health.CheckExecutionDurationBuckets {
		if durationSeconds <= upperBound {
			hist.BucketCounts[i]++
		}
	}
	hist.Count++
	hist.Sum += durationSeconds
	kh.metricsMu.Unlock()
}

// DeleteCheckExecutionDuration removes the cumulative histogram entry for a deleted check.
func (kh *Kuberhealthy) DeleteCheckExecutionDuration(namespace string, check string) {
	// Guard against nil receiver or empty check name.
	if kh == nil || check == "" {
		return
	}

	key := namespace + "/" + check
	kh.metricsMu.Lock()
	delete(kh.metricsSnapshot.CheckExecutionDurations, key)
	kh.metricsMu.Unlock()
}

// PruneCheckExecutionDurations removes histogram entries whose namespace/check key is absent from activeKeys.
func (kh *Kuberhealthy) PruneCheckExecutionDurations(activeKeys map[string]struct{}) {
	// Guard against nil receiver usage.
	if kh == nil {
		return
	}

	kh.metricsMu.Lock()
	for key := range kh.metricsSnapshot.CheckExecutionDurations {
		_, active := activeKeys[key]
		if !active {
			delete(kh.metricsSnapshot.CheckExecutionDurations, key)
		}
	}
	kh.metricsMu.Unlock()
}

// MetricsSnapshot returns a copy of controller metrics for export.
func (kh *Kuberhealthy) MetricsSnapshot() health.ControllerMetrics {
	// Default snapshot when the controller is unavailable.
	if kh == nil {
		return health.NewControllerMetrics()
	}

	// Build a copy to avoid exposing internal maps.
	kh.metricsMu.Lock()
	copySnapshot := health.NewControllerMetrics()
	copySnapshot.IsLeader = kh.IsLeader()
	copySnapshot.SchedulerLoopDurationSeconds = kh.metricsSnapshot.SchedulerLoopDurationSeconds
	copySnapshot.SchedulerDueChecks = kh.metricsSnapshot.SchedulerDueChecks
	copySnapshot.ReaperLastSweepDurationSeconds = kh.metricsSnapshot.ReaperLastSweepDurationSeconds
	for reason, count := range kh.metricsSnapshot.ReaperDeletedPodsTotalByReason {
		copySnapshot.ReaperDeletedPodsTotalByReason[reason] = count
	}
	histKeys := make([]string, 0, len(kh.metricsSnapshot.CheckExecutionDurations))
	for key := range kh.metricsSnapshot.CheckExecutionDurations {
		histKeys = append(histKeys, key)
	}
	sort.Strings(histKeys)
	for _, key := range histKeys {
		src := kh.metricsSnapshot.CheckExecutionDurations[key]
		bucketsCopy := make([]uint64, len(src.BucketCounts))
		copy(bucketsCopy, src.BucketCounts)
		copySnapshot.CheckExecutionDurations = append(copySnapshot.CheckExecutionDurations, health.DurationHistogram{
			Namespace:    src.Namespace,
			Check:        src.Check,
			BucketCounts: bucketsCopy,
			Count:        src.Count,
			Sum:          src.Sum,
		})
	}
	kh.metricsMu.Unlock()

	return copySnapshot
}
