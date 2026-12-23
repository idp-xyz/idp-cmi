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
  A write of memory that was stored by then is the `201` it is.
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

Not counted: the replay of an `Idempotency-Key` (the request it repeats was counted), a caller who left before the write was committed (499; one
who leaves after that left a write behind, and it is counted as `stored` or `flagged`), and a request without a valid token
(401: it is not known to be a write of anyone). All six series are there from the start, at 0, so the first refusal of a process is an increase.

## Known limits

- **Few requests.** Fewer than 3 real requests a minute raise no alert about errors, even if all of them fail.
- **`IdpCmiErrorBudgetBurnSlow` can come long after a short outage is over**: its window is an hour and it waits 30 minutes. After two minutes
  without any success under steady traffic it was quiet 28 minutes after the start and firing at 35.
- **Callers who give up first.** A caller who leaves before the CMI answers is a 499 and not in the budget, so an outage that only makes the CMI slow is
  not seen by the two budget alerts: it shows as `IdpCmiResolveSlow` (resolve only) or, when the database does not answer at all, as
  `IdpCmiDatabaseDown`.
- **A caller who leaves during an approval check** (a transition with an `approvalRef`) is still answered 503 `APPROVAL_UNAVAILABLE`, which is in the budget.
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

### Writes under an `Idempotency-Key`

On the four routes that take a key (`POST /v1/memory/records`, `/v1/memory/facts`, `/v1/knowledge/documents`, `/api/v1/knowledge/documents`) what is
written and the key are one transaction (ADR-0001 D100, D101): both are there or neither, and requests with the same key wait for each other.
What that does not cover:

- **While old and new replicas run side by side** (an upgrade across D100, for documents across D101, or back), a replica of the older release takes
  no lock:

  | What happens | Records, or versions of a document |
  |---|---|
  | the older replica saves the key first | 1: the newer one undoes its write and repeats the older one's answer |
  | the newer replica saves the key first | 2: the older one had committed its record before it looked at the key |
  | the older replica stores a record and not its key, and the retry reaches a newer one | 2 |

- **The last try of a caller that runs out of time while the key is saved** leaves nothing.
- **Two first requests at once with one key both embed the document**: that comes before the transaction. One of them writes.
- **An erasure between a request and its retry** takes the key with the record, so a late retry writes the record again.
- **A node of the API that vanishes** (power, a network partition) keeps the lock on its key until PostgreSQL gives the connection up, by default
  after about two hours, and retries with that key time out until then. Shorter keepalives of the server's side can be set in
  the connection string (`tcp_keepalives_idle`, `tcp_keepalives_interval`, `tcp_keepalives_count`). A process that crashes or is killed frees the lock at once.
- **The rate limit comes before the key**: the retry of a write that was stored can be answered 429.
- **A commit whose outcome is not known** is answered 5xx. A retry repeats the answer or writes once.
- **Whether an answer arrived is not known here.** A write is counted when it is stored, also when its answer is lost; the retry is a replay and is
  not counted.
- **What was written twice before D100 and D101** stays.
- **A key is kept for 24 hours.** The same request after that is a new one.

### Vectors

A record of memory is stored first and embedded after its commit (ADR-0001 D101). Its caller waits for the vector, at most `embedding.writeTimeout`
(3 seconds unless it is set: less than the 5 seconds idp-host gives a write). When there is none by then - the endpoint is slow or fails, the caller left, eight writes are being embedded already - the
write is answered 201 all the same, and the projection embeds the record in its next pass. Until then the record is found by its words only.

- **A write without an `Idempotency-Key` whose caller gives up while it is embedded is stored**, and a retry stores it again: `POST /v1/memory/records` without
  a key, and sharing, which has none. Before D101 such a write was undone. A fact answers `unchanged`, and a consolidation has used up its input.
- **A consolidation is embedded as one batch**: when the endpoint refuses one of its statements, none of them has a vector until the projection.
- **The projection embeds what has no vector of the current model, and only that** (ADR-0001 D102). For the rest it marks the event as done. What has its
  vector from the write, and so costs one call and not two: a new record of memory, and the chunks of a document that was sent with a sensitivity
  within the ceiling. What the background embeds as before: converted originals, documents sent without a sensitivity, whatever was written while
  the endpoint was away or slow, and every row after the model was changed. A record that is projected in the moment between its commit and its
  vector is still embedded twice; both vectors are of the same text.
- **"projected events" in the worker's log counts events, not calls of the embedder.** The calls are `idp_cmi_embedding_requests_total{role="documents"}`.
- **`idp_cmi_embedding_last_success_timestamp_seconds{role="documents"}` is each process's own**, and 0 before its first success. A healthy worker with
  nothing to embed can stay at 0 or grow old. An alert on its age takes the `max` over the processes, and asks for a backlog or for failures as well.
- **An `api` and a `worker` that differ in `maxMemoryTokens`, `dimensions` or `baseUrl`**: these are not part of the model's identity, so the vector of the
  write stays, where the worker's used to replace it. To have everything embedded again, change `embedding.model`.
- **A ceiling that is lowered while the background embeds**: `externalModelCeiling` is a condition of every vector and every failure that is written,
  for records and for chunks. The two loops cannot hold the policy while they write (their role may only read it): what is missed is a change that
  commits between a statement of theirs and the commit of its batch, which is at most 200 rows. Such a vector stays until the policy is set again.
- **A document is embedded before its source, its base, the caller's right to it and its quota are checked**: a request that is refused then has cost a
  call, and its text went to the endpoint (within the ceiling). A document without a sensitivity is not embedded at the write, because its base's
  default is not known yet, and neither is one whose policy could not be read; the projection does both.
- **Each record is one row version more than before** (it is inserted, then given its vector). What that costs with an HNSW index was not measured.

## Not covered here

The database backup is a Kubernetes CronJob, not part of this service; alert on it where the CronJob is deployed
(kube-state-metrics: `time() - kube_cronjob_status_last_successful_time{cronjob="pg-backup"} > 7200`).
