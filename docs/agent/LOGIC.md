# Logic Overview

Four primary flows starting in `cmd/kuberhealthy`:

## Startup and Configuration

1. `main` loads configuration via `setUp`, which reads environment variables
   into the `GlobalConfig` struct defined in `cmd/kuberhealthy/config.go`.
2. Kubernetes REST clients and the controller-runtime client are created once
   so the process can watch `HealthCheck` resources and interact with
   pods, events, and other cluster state.
3. `kuberhealthy.New` creates the controller instance, wiring in the context and
   optional shutdown notifier channel used later during graceful termination.
4. `Globals.kh.StartBase` initializes controller state without starting leader-only
   loops.
5. `StartWebServer` builds the HTTP multiplexer and starts HTTP/TLS listeners
   for status pages, reporting, metrics, and helper endpoints on every replica.
6. When leader election is enabled, each replica attempts to acquire the Lease.
   The leader runs `StartLeaderTasks` to launch scheduling, timeout recovery,
   and CRD watches. Non-leaders continue to serve HTTP only.
7. When leader election is disabled, `StartLeaderTasks` is invoked directly.

## Scheduling and Running Checks

1. `startScheduleLoop` in `internal/kuberhealthy` evaluates known checks and
   determines whether any need to run based on the stored status and the
   configured intervals.
2. When a run is due, the controller stores the run UUID and start time together.
   It then creates a `Pod` derived from the check's embedded `PodSpec` with
   identifying labels and run metadata. If pod creation fails, a single status
   update records the failure, clears the UUID, and restores the previous
   scheduler timestamp. Each retry checks that the UUID still matches.
   After repeated transient API errors, the leader continues retrying with
   increasing delays in the background and wakes the scheduler on recovery.
3. The controller monitors the pod lifecycle. It enforces timeouts with a small
   grace period and records Kubernetes events that describe failures.
4. Once a pod exits successfully, the controller waits for a report from the pod
   before marking the run complete.
5. Built-in HTTP/TCP checks instead run in a goroutine with a deadline derived
   from the original run start, including bookkeeping time. Per-run UUID-scoped
   cancellation stops a probe when its check is stopped or deleted; stale cleanup
   cannot cancel a replacement run.
6. Built-in results use the same UUID and stored-deadline guard as pod reports.
   Expired results are dropped without report events, leaving the timeout watcher
   to record the failure.

## Reporting Results

1. Check pods submit their status to the `/check` endpoint on the HTTP server.
2. `checkReportHandler` validates the payload and verifies the run UUID.
3. The report status update rechecks the UUID and records the result and elapsed
   time from the stored run start to receipt of the report. If the start time
   is missing or later than receipt, the update resets the duration to zero.
   It clears the UUID so the scheduler can start the next run. The Prometheus
   exporter reads the stored duration.

## Pod Reaping

1. The reaper runs once per minute to remove stale checker pods.
2. Pods that remain running, pending, or unknown beyond twice the timeout (with
   a five minute minimum) are deleted as timed out.
3. Completed pods are trimmed by `KH_MAX_COMPLETED_POD_COUNT`, with `0`
   deleting all completed pods on the next sweep.
4. Failed pods are trimmed by `KH_MAX_ERROR_POD_COUNT` and by
   `KH_ERROR_POD_RETENTION_TIME` when configured.
5. `KH_MAX_CHECK_POD_AGE` deletes any checker pod that exceeds the configured
   age regardless of phase.

## Metrics and Status Surfaces

1. The `/json` endpoint renders a JSON document summarizing each known check
   using the data persisted in the `status` block.
2. `internal/metrics/exporter.go` constructs Prometheus metrics from the stored
   results, exposing `kuberhealthy_check` and related series via the
   `/metrics` endpoint.
3. Optional helper endpoints allow triggering runs on-demand, streaming pod
   logs, and downloading the OpenAPI schema, all of which reuse the shared
   `Globals` clients.

## Legacy Conversion

Kuberhealthy v3 does not ship conversion webhooks or backward compatibility
paths. Legacy v2 custom resources (including the old `KuberhealthyCheck` kind,
`KuberhealthyJob`, and `KuberhealthyState`) must be migrated to
`HealthCheck` objects.
