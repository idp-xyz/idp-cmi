# idp-cmi observability

`alerts.yaml` holds Prometheus rules (plain rule-file format); `alerts_test.yaml` is their unit test. CI runs both on every push to `main`
and every pull request (`.github/workflows/ci.yml`); the same from the repository's root:

    image=ghcr.io/idp-xyz/mirror:docker.io__prom__prometheus__v3.14.0@sha256:5ce7540c3c00ef4ab0c9d2c995c6a5b9c421f44b4a115d97a2c7af3b1c21cbb0
    docker run --rm -v "$PWD/deploy/observability:/r:ro" -w /r --entrypoint promtool "$image" check rules alerts.yaml
    docker run --rm -v "$PWD/deploy/observability:/r:ro" -w /r --entrypoint promtool "$image" test rules alerts_test.yaml

`go test ./tests/deploy` also checks that every `idp_cmi_` metric the rules read is exported by the code, that every route they name is
a route of the API, and that every alert has a case in `alerts_test.yaml` in which it fires and one in which it stays quiet.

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
| Callers' requests that do not fail with 5xx / all callers' requests | 99.5 % | `idp_cmi:availability:ratio_rate1h`, burn alerts |
| p95 latency of `POST /v1/context/resolve` | under 1 s | `idp_cmi:resolve_latency_p95:5m` |
| Age of the oldest unprocessed embedding projection event | under 10 min | `idp_cmi_projection_oldest_age_seconds` |

The objectives are starting values chosen without production traffic; revisit them after a month of real data.

What the availability counts (ADR-0001 D99):

- Callers' requests only. The probes (`/healthz`, `/readyz`), `/version` and what matched no route (`unmatched`: 401 and 404) are left out of
  every recording rule. The probes come to the API's own port, about 0.5 a second for two replicas: they would hold the traffic floors of the
  alerts up by themselves and thin every failure out, and `/readyz` answers 503 when the database is away, which `IdpCmiDatabaseDown` says.
- No 5xx yet is 100 %. No requests in the hour is no value, not 100 %.
- A caller who closed the connection before the answer is counted as status `499`, which is not a failure. A deadline of the service's own is one.
  Breaking off while sending the body is a 499 too on the routes that write memory and members' or administrators' documents; the other routes
  decode the body as it arrives and answer 400, which is no failure either.
- A handler that panics is a `500` of its route.
- `IdpCmiErrorBudgetBurnSlow` has its floor on the requests of the same hour (`idp_cmi:requests:rate1h`), `IdpCmiErrorBudgetBurnFast` on the same
  five minutes (`idp_cmi:requests:rate5m`).

## Metrics added for operations

| Metric | Meaning |
|---|---|
| `idp_cmi_memory_writes_total{outcome}` | requests to write memory, by how they were answered; see below |
| `idp_cmi_projection_pending`, `idp_cmi_projection_oldest_age_seconds` | embedding outbox backlog across tenants |
| `idp_cmi_db_up` | 1 when the process can reach PostgreSQL, 0 when it cannot. A scrape asks the database once, with one deadline of 2 seconds for all its gauges: when the database hangs, the scrape still answers within 3 seconds, and the gauges read from it have no value |
| `idp_cmi_run_form{form}` | 1, labelled `serve`, `api` or `worker` (ADR-0001 D97): says which form is missing when `idp_cmi_db_up` of another one still answers |
| `idp_cmi_erasures_waiting_for_store`, `idp_cmi_erasures_waiting_oldest_seconds` | erasures held up by the object store, all tenants, from the database: the same in every process, so take the max, not the sum |

### The outcomes of a write

`idp_cmi_memory_writes_total` counts each `POST /v1/memory/records` and `POST /v1/memory/facts` once, by its final answer (ADR-0001 D99):

| `outcome` | The request |
|---|---|
| `stored` | was stored; also a fact whose value is the current one already (`unchanged`) |
| `flagged` | was stored, and is quarantined by the injection scan |
| `quota` | was refused with 429 `QUOTA_EXCEEDED`: the scope or the tenant is full |
| `rate_limited` | was refused with 429 `RATE_LIMITED` |
| `rejected` | was refused with any other 4xx: an invalid payload or an unknown field, a source that is not registered, above the writer's ceiling, a caller without the writer role, not a member of the unit, denied by the policy, an `Idempotency-Key` used for another request, a subject who is being erased, a fact older than the current one |
| `failed` | failed in the service (5xx), at whatever step; a handler that panicked is one of them |

Not counted: the replay of an `Idempotency-Key` (the request it repeats was counted), a caller who left (499), and a request without a valid token
(401: it is not known to be a write of anyone). All six series are there from the start, at 0, so the first refusal of a process is an increase.

## Known limits

- **Few requests.** Fewer than 3 real requests a minute raise no alert about errors, even if all of them fail.
- **`IdpCmiErrorBudgetBurnSlow` can come long after a short outage is over**: its window is an hour and it waits 30 minutes. After two minutes
  without any success under steady traffic it was quiet 28 minutes after the start and firing at 35.
- **Callers who give up first.** A caller who leaves before the CMI answers is a 499 and not in the budget, so an outage that only makes the CMI slow is
  not seen by the two budget alerts: it shows as `IdpCmiResolveSlow` (resolve only) or, when the database does not answer at all, as
  `IdpCmiDatabaseDown`.
- **A caller who leaves during an approval check** (a transition with an `approvalRef`) is still answered 503 `APPROVAL_UNAVAILABLE`, which is in the budget.
- **A record that was stored while saving its `Idempotency-Key` failed** is answered 5xx and counted `failed`: the record and the key are two
  transactions. A retry with the same key finds no key and writes again: a second record on `/v1/memory/records`, the same one on
  `/v1/memory/facts` (the value is `unchanged`). It is the same when the caller leaves in that moment, only with 499 and no count.
- **The first scrape.** What a process counts before it is scraped for the first time is not seen by `rate()` and `increase()` (one scrape interval).
- **`idp_cmi_http_requests_total{route,status}` is not exported in advance**: a status has no series before its first request, and that request is not
  seen. The alerts on errors come later for it, they are not lost: 4 failing requests a minute spread over 20 new series were still pending
  after 12 minutes and fired at 15.
- **`IdpCmiProjectionBacklog` without embeddings**: a write queues a projection event whether or not an embedding endpoint is configured, and only a
  worker with one takes them. A deployment without one fires this alert for ever after its first write. The shipped configuration has one.
- **`IdpCmiResolveSlow` has no traffic floor**: a single slow resolution can be the p95.
- **What the budget includes.** 503 `NOT_CONFIGURED`, `PDP_UNAVAILABLE` and `APPROVAL_UNAVAILABLE` and 502 `SYNC_FAILED` are failures here on purpose: a caller
  uses what is not set up, or a system this one depends on is away, and both are worth knowing.
- **An identity provider that is away is seen by no rule**: every token that cannot be verified is a 401, like a wrong one.
- **The alerts on writes are about the two routes above.** Sharing, consolidation, evaluations, documents and imports, and the quotas of those,
  are not in this counter.
- **`IdpCmiDatabaseDown` takes the `min()`** of all processes: two replicas that lose the database in turn look like one outage without a break.
- **The API's probes stay on its own port**: a readiness probe has to ask where the callers do. The rules leave them out instead.

## Not covered here

The database backup is a Kubernetes CronJob, not part of this service; alert on it where the CronJob is deployed
(kube-state-metrics: `time() - kube_cronjob_status_last_successful_time{cronjob="pg-backup"} > 7200`).
