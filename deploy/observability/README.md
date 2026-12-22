# idp-cmi observability

`alerts.yaml` holds Prometheus rules (plain rule-file format); `alerts_test.yaml` is their unit test:

    docker run --rm -v "$PWD:/r:ro" --entrypoint sh prom/prometheus:v3.14.0 -c 'cd /r && promtool check rules alerts.yaml && promtool test rules alerts_test.yaml'

`go test ./tests/deploy` also checks that every `idp_cmi_` metric the rules read is exported by the code, and that every route they name is
a route of the API.

## Two forms (ADR-0001 D97, D98)

The service runs as `api` and `worker`, two Deployments. Scrape both: the metrics port is 9565 in each, and each has a NetworkPolicy that
admits the namespace `observability` there.

| Which process has it | Metrics |
|---|---|
| the API only | `idp_cmi_http_*`, `idp_cmi_resolves_total`, `idp_cmi_memory_writes_total`, `idp_cmi_query_endpoint_*`, everything with `role="query"` |
| the worker only | `idp_cmi_conversions_total`, `idp_cmi_pending_expired_total` |
| both, each its own count | embedding calls and failures with `role="documents"` (the API embeds a memory as it is written, the worker the rest): add them up |
| both, the same number (it is read from the database) | `idp_cmi_projection_*`, `idp_cmi_erasures_waiting_*`: take the max |
| both, about itself | `idp_cmi_run_form`, `idp_cmi_db_up` |

`IdpCmiMetricsMissing` means that no API is there, `IdpCmiWorkerMissing` that no worker is. Both read `idp_cmi_run_form`, which releases before
D97 do not export: load these rules after both Deployments run the new release, or they fire.

The `route` label is the route's pattern (`POST /v1/context/resolve`). Before D98 every authenticated route was counted as `unmatched`, so
`IdpCmiResolveSlow` could not fire and dashboards by route showed one line; `unmatched` is now only what matched no route or had no valid token.

## Service level objectives (30 days)

| SLI | Objective | Where |
|---|---|---|
| Requests that do not fail with 5xx / all requests | 99.5 % | `idp_cmi:availability:ratio_rate1h`, burn alerts |
| p95 latency of `POST /v1/context/resolve` | under 1 s | `idp_cmi:resolve_latency_p95:5m` |
| Age of the oldest unprocessed embedding projection event | under 10 min | `idp_cmi_projection_oldest_age_seconds` |

The objectives are starting values chosen without production traffic; revisit them after a month of real data.

## Metrics added for operations

| Metric | Meaning |
|---|---|
| `idp_cmi_memory_writes_total{outcome}` | `stored`, `flagged` (stored but quarantined by the injection scan), `rejected` (invalid, unregistered source, ceiling), `quota`, `rate_limited` |
| `idp_cmi_projection_pending`, `idp_cmi_projection_oldest_age_seconds` | embedding outbox backlog across tenants |
| `idp_cmi_db_up` | 1 when the process can reach PostgreSQL |
| `idp_cmi_run_form{form}` | 1, labelled `serve`, `api` or `worker` (ADR-0001 D97): says which form is missing when `idp_cmi_db_up` of another one still answers |
| `idp_cmi_erasures_waiting_for_store`, `idp_cmi_erasures_waiting_oldest_seconds` | erasures held up by the object store, all tenants, from the database: the same in every process, so take the max, not the sum |

## Not covered here

The database backup is a Kubernetes CronJob, not part of this service; alert on it where the CronJob is deployed
(kube-state-metrics: `time() - kube_cronjob_status_last_successful_time{cronjob="pg-backup"} > 7200`).
