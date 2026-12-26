# HTTP API and Endpoints

## Status UI and JSON summary

- `GET /` serves the HTML status UI.
- `GET /json` returns the JSON summary of all HealthChecks. Use `?namespace=<ns1,ns2>` to filter.

## Metrics and health probes

- `GET /metrics` returns Prometheus metrics.
- `GET /healthz` returns controller liveness status.

## Check reporting

Checker pods report to the `/check` endpoint. The controller injects these environment variables into every check pod:

| Variable | Description |
|---|---|
| `KH_REPORTING_URL` | Full URL for reporting check results (must end with `/check`) |
| `KH_RUN_UUID` | Run identifier — send as the `kh-run-uuid` header |
| `KH_CHECK_RUN_DEADLINE` | Unix timestamp deadline for reporting |
| `KH_POD_NAMESPACE` | Namespace the checker pod is running in |

The request must be a JSON payload with `ok` and `errors` fields (case-insensitive), for example:

```json
{
  "ok": true,
  "errors": []
}
```
Set `Content-Type: application/json`.

After accepting a checker pod's result, Kuberhealthy records the elapsed time
from the controller's run start to receipt of the report. The
`kuberhealthy_check_duration_seconds` gauge exposes this value in seconds.
If the start time is missing or later than the receipt time, the gauge reports
zero for that run.

## Manual run and log access

- `POST /api/run?namespace=<namespace>&healthcheck=<healthcheck>` triggers an immediate
  run of a HealthCheck.
- `GET /api/events?namespace=<namespace>&healthcheck=<healthcheck>` returns Kubernetes
  events for a HealthCheck.
- `GET /api/logs?namespace=<namespace>&healthcheck=<healthcheck>&pod=<pod>&format=text`
  fetches pod logs for a check run.
- `GET /api/logs/stream?namespace=<namespace>&healthcheck=<healthcheck>&pod=<pod>`
  streams logs.

## OpenAPI schema

- `GET /openapi.yaml` serves the OpenAPI schema in YAML format.
- `GET /openapi.json` serves the OpenAPI schema in JSON format.
