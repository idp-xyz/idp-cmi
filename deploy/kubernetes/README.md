# idp-cmi on Kubernetes

The platform repository composes these manifests (`deploy/kubernetes/full`) and runs them on kind with enforced NetworkPolicies
(`tests/kind/full.sh`). `tests/deploy` checks them for internal consistency. Addresses, hosts and keys here are placeholders.

| File | Content |
|---|---|
| `namespace.yaml` | `idp-cmi`, restricted pod security standard |
| `cmi.yaml` | the API: Deployment `idp-cmi` (`idp-cmi api`, 2 replicas) and its Service; and what both forms share: ServiceAccount, env ConfigMap, model ConfigMap (`cmi.yaml`: embedding endpoint, consolidation model; no secrets inside) |
| `worker.yaml` | the background work: Deployment `idp-cmi-worker` (`idp-cmi worker`, 1 replica; more may run). No Service; its probes are plain http on the metrics port |
| `migrate-job.yaml` | schema migrations as the schema owner, run before a rollout |
| `networkpolicy.yaml` | default deny; DNS; the API: ingress on 8550 (HOST, EER, Workspace, ingress) and 9565 (observability), egress to PostgreSQL, the IdP, the model endpoints, the originals' store and the OTLP collector; the worker: ingress on 9565 only, the same egress without the IdP |
| `../observability/alerts.yaml` | Prometheus rules (SLO recordings, 10 alerts) and `alerts_test.yaml` (`promtool test rules`); SLOs, and which form has which metric, in `../observability/README.md` |
| `secrets.example.yaml` | the Secrets the manifests reference, with placeholders - create them with your secret management |
| `kustomization.yaml` | the overlay root; pin the image by digest |

## The two forms

Always deploy both (ADR-0001 D97, D98): the API queues conversions, imports, connector jobs, erasure purges and vectors, and only the worker
does them.

Both read the ConfigMap `idp-cmi-env`. The worker's Deployment empties `IDP_CMI_TLS_CERT_FILE`, `IDP_CMI_TLS_KEY_FILE` and
`IDP_IDENTITY_CA_FILE`, which it never reads, so it mounts neither the server's private key nor the IdP's CA. An overlay that adds a file to the
ConfigMap mounts it in both Deployments when both read it: the originals' keys, and the key of every endpoint in `cmi.yaml` (the whole file is
read by both).

An overlay that turns on `knowledge.conversion` adds these **to the worker only**: the container port of `IDP_CMI_INGEST_LISTEN` and a Service of
its own that selects `app.kubernetes.io/component: cmi-worker`; the ticket key (mode 0400, owned by the pod's user) and the client secret, with
`tokenCaFile` if the token endpoint needs one; ingress on that port from the ingest sandbox; egress to the system gateway and the token endpoint.
The API needs none of it.

## Rollout order

A new release: Secrets → migrate Job → both Deployments.

From one Deployment that ran `serve` to the two forms:

1. **the worker**: the Deployment `idp-cmi-worker` with its NetworkPolicy, and everything it has to reach or be reached by opened for it, on
   both sides (the system gateway has to admit it, the ingest sandbox has to be let out to it). Policies add up, so what the old pods have stays
   as long as they run: keep it in a policy of its own that step 4 deletes. Wait until the worker is Ready. The old pods still do everything;
   both taking work at once is safe (locks and leases);
2. **the Service of the file endpoint**: its selector becomes `cmi-worker`;
3. **the API**: the Deployment `idp-cmi` with the command `api`; wait for the rollout;
4. **take away what only the old pods needed**: the system gateway and the file endpoint, for `app.kubernetes.io/component: cmi`;
5. the alert rules (they read `idp_cmi_run_form`, which releases before D97 do not export).

A policy that moves from the old pods to the worker while the old pods still take conversions cuts them off from the system gateway, and every
attempt they lose counts against the job's limit. Back again is the reverse: open the old pods' flows, the API's Deployment to `serve` (with the
file endpoint's port, keys and secret), the Service, then delete `idp-cmi-worker`.
There is no migration in between.
