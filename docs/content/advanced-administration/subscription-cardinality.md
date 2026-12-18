# Subscription Cardinality

Cardinality refers to the number of unique label combinations that Limitador and Prometheus must track across rate-limiting counters and metrics. High cardinality increases memory consumption, slows queries, and can destabilize both rate limiting and observability.

This guide explains the cardinality dimensions in MaaS, when they become a problem, and how to keep them under control.

## How Cardinality Arises

The controller generates one Kuadrant **TokenRateLimitPolicy** (TRLP) per model, shared by every MaaSSubscription that references it. The TRLP has one limit per distinct set of `tokenRateLimits` on that model, so subscriptions with identical rates share a limit. Each limit counts per subscription and per user (counters `selected_subscription_id` and `userid` for subscriptions created after the short-ID rollout, or `selected_subscription_key` and `userid` for pre-upgrade subscriptions), so sharing a limit never means sharing a budget. Limitador maintains a separate counter for each unique combination of those values. Prometheus telemetry intentionally exposes only bounded tenant/priority/outcome dimensions and `model`; identity and billing fields are retained in OTel/Loki access logs.

A rate set that still has both generations is split into two limits so the counter expressions can differ. That extra limit is copied into every gateway ActionSet, so clusters with many leftover pre-upgrade subscriptions keep more of the wasm-config size until those CRs are replaced. See [Upgrade to 3.6](../migration/upgrade-to-3.6.md#trade-off-size-savings-only-accrue-on-new-subscriptions).

Limits and counters scale differently:

```
limits per model = distinct rate sets among the subscriptions on that model
counters         ≈ subscriptions × models × unique_users × rate_limit_windows
```

Model references with `unlimited: true` add no counters. All unlimited subscriptions on a model share one limit without rates, so Limitador only records their usage metrics.

Prometheus no longer multiplies series by user or subscription values. Those
identities still affect Limitador's internal quota counters and Loki query
volume, but are not emitted as Prometheus labels.

## Gateway Config Size

Kuadrant renders every TRLP limit into one wasm config object per gateway, `kuadrant-{gateway-name}` in the gateway namespace (an `EnvoyFilter` on Kuadrant 1.5 and later, a `WasmPlugin` on 1.4.x). Each limit becomes two actions, a request-time check and a response-time token report, in every route-match ActionSet, so the object grows roughly with:

```
size ≈ limits × route_matches × listeners × hostnames × 2 actions
```

At the default LLMInferenceService shape (**19 route matches**), one limit costs about 27 KB per listener. Before RHOAIENG-95277 every subscription and model pair got its own limit, and the object grew until it hit the etcd object size limit (1.5 MiB by default). Now a subscription at an existing rate adds one clause to that limit's predicate: about 80 bytes in the TRLP and about 3 KB per listener in the gateway config. A subscription at a new rate still adds a whole limit.

When body-based routing is the only path clients use, you can cut each model's match count from **19 to 9** with the KServe LLMInferenceService annotation `serving.kserve.io/model-based-routing-only: "true"`. That drops the unused per-model path matches (`/{namespace}/{name}/...` and `/publishers/...`) and keeps header-based model routing. See [Reduce LLMInferenceService route matches](#reduce-llminferenceservice-route-matches).

To keep the object small, reuse a small set of standard rates across subscriptions instead of giving each subscription its own numbers. Spell them the same way too: `100/1m` and `100/60s` are different rate sets.

```bash
# Gateway wasm config size in bytes, as compact JSON. Kuadrant 1.5+ writes an EnvoyFilter:
kubectl get envoyfilter kuadrant-maas-default-gateway -n openshift-ingress -o json | jq -c . | wc -c

# Kuadrant 1.4.x writes a WasmPlugin with the same name instead:
kubectl get wasmplugin kuadrant-maas-default-gateway -n openshift-ingress -o json | jq -c . | wc -c

# Limits per model TRLP
kubectl get tokenratelimitpolicy -A -o json | \
  jq -r '.items[] | "\(.metadata.namespace)/\(.metadata.name): \(.spec.limits | length) limits"'
```

## Users vs Groups

MaaSAuthPolicy and MaaSSubscription both accept `users` and `groups` in their subject/owner fields. The choice directly affects cardinality.

### Prefer groups for human users

Groups create **one** identity entry per group, regardless of how many users belong to that group. Adding a user to a group does not add a new counter or label value — the user inherits the group's subscription.

```yaml
spec:
  owner:
    groups:
      - name: data-science-team    # One counter, many users
    users: []
```

### Reserve users for service accounts

The `users` field creates a **separate counter per entry**. Listing 500
individual human users in `owner.users` creates 500 distinct rate-limit
counters per model per window, but does not create 500 Prometheus `user` label
values.

Use `users` only for:

- Kubernetes **ServiceAccounts** used by CI/CD pipelines or automation
- Programmatic identities that need individual rate limits distinct from any group

```yaml
spec:
  owner:
    groups:
      - name: ml-engineers          # Human users go here
    users:
      - system:serviceaccount:ci:pipeline-bot   # Individual tracking justified
```

### Impact summary

| Approach | Counters per model per window | Prometheus label values | Recommended for |
|----------|-------------------------------|------------------------|-----------------|
| 1 group with 500 users | 1 | bounded tenant/model values | Human users |
| 500 individual users | 500 | bounded tenant/model values | Not recommended |
| 5 service accounts | 5 | bounded tenant/model values | CI/CD, automation |

## Telemetry Label Cardinality

The MaasTenantConfig CR controls model visibility and log identity capture. The
legacy metric identity fields remain accepted but do not add Prometheus labels.

| Field | Default | Cardinality impact | Recommendation |
|-------|---------|-------------------|----------------|
| `captureOrganization` | accepted for compatibility | No Prometheus effect | Use `logs.captureOrganization` for Loki |
| `captureUser` | accepted for compatibility | No Prometheus effect | Use `logs.captureUser` for Loki |
| `captureGroup` | `false` | No Prometheus effect | Keep disabled unless a separate consumer needs it |
| `captureModelUsage` | `true` | Model-level Prometheus dimension | Safe for typical deployments (tens of models) |

To check or change these settings:

```bash
kubectl get maastenantconfig default-tenant -n models-as-a-service \
  -o jsonpath='{.spec.telemetry.metrics}' | jq .
```

To control identity in usage logs:

```bash
kubectl patch maastenantconfig default-tenant -n models-as-a-service --type=merge \
  -p '{"spec":{"telemetry":{"logs":{"captureUser": false,"captureOrganization": true}}}}'
```

## Cardinality Limits and Observed Impact

### Limitador

Limitador stores one counter per unique combination of (namespace, label values, window). When counters grow large:

- **Memory usage increases** — each counter consumes memory in Limitador pods. With Redis persistence, this also increases Redis memory.
- **Lookup latency rises** — counter lookups become slower as the keyspace grows.
- **Pod restarts lose state** — without Redis persistence, all counters reset on pod restart (see [Limitador Persistence](limitador-persistence.md)).

There is no hard-coded limit on counter count in Limitador, but practical limits depend on your pod memory allocation and whether you use in-memory or Redis storage.

### Prometheus

High cardinality in the remaining model/tenant metrics is bounded by the
deployed model and tenant inventory. Identity cardinality affects Limitador
internal counters and Loki rather than Prometheus series.

- **Prometheus memory and storage** — each unique label combination creates a new time series.
- **Query performance** — model/tenant series still grow with inventory.
- **Dashboard responsiveness** — Perses panels using high-cardinality metrics may time out.

Gateway latency metrics use bounded tenant scope and no subscription or user
labels. See [Metrics & Dashboards](../observability/metrics-and-dashboards.md#gateway-latency-tracking).

## Monitoring Cardinality

### Check current counter counts

Query Limitador's counter count through Prometheus:

```promql
# Number of active rate-limit counters
limitador_up
```

### Check Prometheus cardinality

```promql
# Count unique model label values on usage metrics
count(count by (model) (authorized_hits))

# Count unique tenant/model series
count by (__name__) ({__name__=~"authorized_hits|authorized_calls|limited_calls"})

# Total time series for MaaS usage metrics
count({__name__=~"authorized_hits|authorized_calls|limited_calls"})
```

### Check from the CLI

```bash
# List all subscriptions and their owner counts
kubectl get maassubscription -n models-as-a-service -o json | \
  jq -r '.items[] | "\(.metadata.name): groups=\(.spec.owner.groups // [] | length), users=\(.spec.owner.users // [] | length), models=\(.spec.modelRefs | length)"'

# Count total TokenRateLimitPolicies (one per model)
kubectl get tokenratelimitpolicy -A --no-headers | wc -l
```

## Troubleshooting

### Symptom: Limitador memory usage is growing

**Likely cause:** Large number of individual users in `owner.users` across multiple subscriptions.

**Diagnosis:**

```bash
# Find subscriptions with many individual users
kubectl get maassubscription -n models-as-a-service -o json | \
  jq -r '.items[] | select((.spec.owner.users // []) | length > 10) | "\(.metadata.name): \(.spec.owner.users | length) users"'
```

**Fix:** Migrate individual users to groups. Create a Kubernetes group, add users to it, and reference the group in the subscription's `owner.groups` instead of listing users individually.

### Symptom: Prometheus queries for usage metrics are slow

**Likely cause:** A large internal Limitador identity keyspace or Loki
index/stream workload. The legacy metric capture flags do not add Prometheus
identity labels.

**Diagnosis:**

```promql
# Check model cardinality in Prometheus
count(count by (model) (authorized_hits))
```

If this returns hundreds or more, review the model inventory and retention
settings.

**Fix:** Use the OTel/Loki usage dashboards for per-user and per-organization
data. Review Limitador resources and Loki sizing separately.

### Symptom: Rate limiting is not applied consistently

**Likely cause:** A TokenRateLimitPolicy on the route is missing the affected subscription's limit group — for example a policy left stale by an interrupted reconcile. Sharing one HTTPRoute between multiple model references is itself supported: every TRLP on a shared route carries the limit groups of all subscriptions on that route, so whichever policy the gateway enforces covers every tenant (see the note on [multiple model references on one HTTPRoute](../configuration-and-management/quota-and-access-configuration.md#3-define-subscriptions-maassubscription) in the quota configuration guide).

**Diagnosis:**

```bash
# Find TRLPs sharing the same HTTPRoute
kubectl get tokenratelimitpolicy -A -o json | \
  jq -r '.items[] | select(.spec.targetRef.kind=="HTTPRoute") | "\(.metadata.namespace)/\(.metadata.name) → \(.spec.targetRef.name)"' | \
  sort | uniq -d -f2
```

**Fix:** Re-save the model's MaaSModelRef (any metadata change triggers a rebuild of the policies on its route), or delete the stale TokenRateLimitPolicy and let the controller recreate it; then confirm the enforced TRLP's limits include the subscription's identity. Dedicated HTTPRoutes per model are no longer required for correct rate limiting on shared routes.

## Reduce LLMInferenceService route matches

Kuadrant's gateway config size scales with **HTTPRoute matches**, not with how many `backendRef`s share a rule. A default LLMInferenceService HTTPRoute still has about **19 matches** even after Exact paths share a single backend. Ten of those matches are per-model path URLs that body-based OpenAI clients never use once IPP (or Praxis) injects the model-routing header.

KServe LLMInferenceService supports an opt-in annotation that drops those path matches ([kserve/kserve#6306](https://github.com/kserve/kserve/pull/6306)):

```text
serving.kserve.io/model-based-routing-only: "true"
```

Effect on the managed HTTPRoute: about **19 → 9 matches** per model (header-based model routing kept; `/{ns}/{name}/...` and `/publishers/...` path trees removed).

### Where to set it

| Location | Behavior |
|----------|----------|
| **Gateway** annotation on every parent of the route | Applies to services that do not override it. All parents must agree. |
| **LLMInferenceService** `spec.annotations` | Explicit `"true"` or `"false"` wins for that service (overrides Gateway). |

Model-based routing must already be active for the service (`serving.kserve.io/model-based-routing-enabled: "true"` from the workload preset). Without that, the controller does not strip paths (so the route never becomes empty). Values are parsed as booleans (`strconv.ParseBool`).

```bash
kubectl annotate gateway maas-default-gateway -n openshift-ingress \
  serving.kserve.io/model-based-routing-only=true --overwrite
```

```bash
kubectl patch llminferenceservice my-model -n llm --type merge -p '{
  "spec": {
    "annotations": {
      "serving.kserve.io/model-based-routing-only": "true"
    }
  }
}'
```

### Verify

```bash
# Matches on the managed route (expect ~9 when the annotation applied)
kubectl get httproute -n llm -o json | \
  jq -r '.items[] | "\(.metadata.name): rules=\(.spec.rules|length) matches=\([.spec.rules[].matches[]?] | length)"'

# Informational condition on the LLMInferenceService
kubectl get llminferenceservice my-model -n llm -o jsonpath='{range .status.conditions[?(@.type=="PerModelPathsDropped")]}{.status} {.reason} {.message}{"\n"}{end}'
```

`PerModelPathsDropped=True` means per-model paths were removed. `False` reasons include `DisabledOnService`, `NotSetOnAllGateways`, `ModelBasedRoutingNotEnabled`, and `UnrecognizedValue`.

### Trade-offs

- Per-model path URLs stop working for that service (clients must use body-based routing with IPP/Praxis).
- `status.url` falls back to the Gateway root rather than a path URL.
- Off by default — existing path-based integrations keep working until you opt in.

Prefer this when the tenant already standardizes on [body-based inference](../user-guide/inference.md#endpoint-overview). Combine it with [reusing a small set of rates](#gateway-config-size) for the largest EnvoyFilter / WasmPlugin savings.

## Best Practices

1. **Use groups, not individual users** — assign human users to Kubernetes groups and reference groups in `owner.groups`. Reserve `owner.users` for service accounts.
2. **Keep identity capture intentional** — configure `logs.captureUser` and
   `logs.captureOrganization` for the required Loki views; legacy metric
   capture flags do not add Prometheus labels.
3. **Monitor counter growth** — periodically check the number of
   TokenRateLimitPolicies, Limitador counters, Loki streams, and Prometheus
   model/tenant series.
4. **Use Redis for Limitador** in production — persistent storage prevents counter resets on pod restarts and provides better visibility into counter counts. See [Limitador Persistence](limitador-persistence.md).
5. **Prefer dedicated routes per model when practical** — per-tenant model references on a shared HTTPRoute are supported and per-subscription limits stay independent (see the quota configuration guide), but dedicated routes keep TokenRateLimitPolicy and cardinality accounting simpler.
6. **Reuse a small set of rates** - every distinct rate set on a model adds a limit to the gateway wasm config, while another subscription at an existing rate adds only a predicate clause. See [Gateway Config Size](#gateway-config-size).
7. **Prefer model-based-routing-only when using body-based routing** — drops unused LLMInferenceService path matches (~19 → ~9) so Kuadrant pays less per limit. See [Reduce LLMInferenceService route matches](#reduce-llminferenceservice-route-matches).

## Related Documentation

- [Quota and Access Configuration](../configuration-and-management/quota-and-access-configuration.md) — step-by-step subscription setup including the `users` field warning
- [Inference](../user-guide/inference.md) — body-based vs path-based client endpoints
- [Observability](../observability/index.md) — bounded Prometheus metrics, structured usage logs, and dashboard configuration
- [Limitador Persistence](limitador-persistence.md) — configuring Redis for persistent rate-limit counters
- [MaaSSubscription CRD Reference](../reference/crds/maas-subscription.md) — full CRD field reference
